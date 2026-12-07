package metaprompt

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

const (
	// MetaName is the built-in meta prompt that writes a Meta Prompt v2 via
	// save_meta_prompt: //meta.
	MetaName = spec.MetaName

	// MigrateName is the built-in meta prompt that migrates legacy v1 templates
	// and api=1 plugins to v2: //migrate.
	MigrateName = spec.MigrateName

	// PluginName is the built-in meta prompt that builds a Mako Plugin API v2
	// plugin from a description: //plugin.
	PluginName = spec.PluginName
)

var builtins = sync.OnceValue(func() []*MetaPrompt {
	return loadBuiltins(Parse)
})

var builtinsMetadata = sync.OnceValue(func() []*MetaPrompt {
	return loadBuiltins(ParseMetadata)
})

func loadBuiltins(parse func(string, []byte) (*MetaPrompt, error)) []*MetaPrompt {
	var out []*MetaPrompt
	for _, name := range spec.BuiltinNames() {
		data := spec.BuiltinSource(name)
		if data == nil {
			continue
		}
		m, err := parse(name, data)
		if err != nil {
			continue
		}
		m.Builtin = true
		m.Scope = ScopeBuiltin
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *MetaPrompt) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// BuiltinNames returns the names of all built-in meta prompts in order.
func BuiltinNames() []string { return spec.BuiltinNames() }

// BuiltinMetaPrompts are the meta prompts mako comes with, by name in order.
func BuiltinMetaPrompts() []*MetaPrompt { return slices.Clone(builtins()) }

// BuiltinMetaPrompt is the built-in meta prompt called name, nil for none.
func BuiltinMetaPrompt(name string) *MetaPrompt {
	for _, m := range builtins() {
		if m.Name == name {
			return m
		}
	}
	return nil
}

// BuiltinSource is the file of the built-in meta prompt called name, as it
// is written; nil for none.
func BuiltinSource(name string) []byte { return spec.BuiltinSource(name) }

// Reference is the meta prompt language reference, in Markdown.
func Reference() string { return spec.Reference() }

// Find reads the meta prompt called name: the user's from dir, or the built-in
// of that name when dir has none.
func Find(dir, name string) (*MetaPrompt, error) {
	m, err := Load(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinMetaPrompt(name); b != nil {
			return b, nil
		}
	}
	return m, err
}

// LoadAll reads the meta prompts in dir, as LoadDir does, with the built-in
// meta prompts no file of dir stands in for, by name in order.
func LoadAll(dir string) ([]*MetaPrompt, []Broken) {
	out, broken := LoadDir(dir)
	return mergeWithBuiltins(out, broken, builtins())
}

// LoadAllMetadata reads the meta prompts' metadata in dir, as LoadDirMetadata
// does, with the built-in meta prompts' metadata no file of dir stands in for,
// by name in order, without instantiating a JavaScript runtime.
func LoadAllMetadata(dir string) ([]*MetaPrompt, []Broken) {
	out, broken := LoadDirMetadata(dir)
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
