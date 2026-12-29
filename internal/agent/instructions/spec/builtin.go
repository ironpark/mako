package spec

import (
	"embed"
	"fmt"
	"slices"
	"sync"
)

//go:embed builtin/*.md
var builtinFS embed.FS

var builtinSources = map[string]string{
	BuiltinChatTex: "builtin/chat-tex.md",
}

// IsBuiltin reports whether filename corresponds to a shipped built-in instruction.
func IsBuiltin(filename string) bool {
	_, ok := builtinSources[filename]
	return ok
}

// BuiltinFilenames returns the sorted filenames of all embedded built-in instructions.
func BuiltinFilenames() []string {
	out := make([]string, 0, len(builtinSources))
	for name := range builtinSources {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// BuiltinSource returns the raw Markdown bytes of the named embedded built-in,
// or nil if filename is not a built-in.
func BuiltinSource(filename string) []byte {
	path, ok := builtinSources[filename]
	if !ok {
		return nil
	}
	data, err := builtinFS.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

var parsedBuiltins = sync.OnceValue(func() []*Instruction {
	var out []*Instruction
	for filename, path := range builtinSources {
		data, err := builtinFS.ReadFile(path)
		if err != nil {
			continue
		}
		inst, _, err := parseFile(filename, data)
		if err != nil {
			continue
		}
		inst.Builtin = true
		inst.Overridden = false
		inst.Path = ""
		out = append(out, inst)
	}
	SortInstructions(out)
	return out
})

// Builtins returns fresh clones of all embedded built-in instructions, sorted
// by (Order, Filename).
func Builtins() []*Instruction {
	src := parsedBuiltins()
	out := make([]*Instruction, len(src))
	for i, inst := range src {
		out[i] = inst.Clone()
	}
	return out
}

// FormatSwitch returns the file that turns a built-in on or off and otherwise
// leaves it as shipped, so it follows the text of later Mako versions.
func FormatSwitch(enabled bool) []byte {
	return fmt.Appendf(nil, "---\nenabled: %t\n---\n", enabled)
}

// Builtin returns a fresh clone of the embedded built-in instruction with the
// given filename, or nil if none exists.
func Builtin(filename string) *Instruction {
	for _, inst := range parsedBuiltins() {
		if inst.Filename == filename {
			return inst.Clone()
		}
	}
	return nil
}
