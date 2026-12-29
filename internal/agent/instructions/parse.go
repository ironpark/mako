package instructions

import (
	instspec "github.com/ironpark/mako/internal/agent/instructions/spec"
)

// Parse parses and validates an instruction file, including QuickJS syntax
// checking when the body contains non-plain expressions or control-flow tags.
// Plain files (text, {#raw}, and simple {{var}} placeholders) never instantiate
// QuickJS.
func Parse(filename string, content []byte) (*Instruction, error) {
	inst, err := instspec.ParseStatic(filename, content)
	if err != nil {
		return nil, err
	}
	if !inst.IsPlain() {
		if err := checkPureJS(inst.Filename, inst.Compiled()); err != nil {
			return nil, err
		}
	}
	return inst, nil
}

// LoadDir reads and validates every *.md file directly inside dir. Missing
// directories return (nil, nil). Broken files are reported cleanly in broken
// without aborting the load of remaining files.
func LoadDir(dir string) ([]*Instruction, []Broken) {
	return instspec.LoadDirWith(dir, Parse)
}

// LoadAll merges embedded built-in instructions with user files from dir.
// A user file sharing a built-in's filename overrides the built-in (including
// disabling it via enabled: false or customizing its text). Broken files are
// reported without failing the load.
func LoadAll(dir string) ([]*Instruction, []Broken) {
	return instspec.LoadAllWith(dir, Parse)
}
