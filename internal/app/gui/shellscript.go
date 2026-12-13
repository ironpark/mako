package gui

import (
	"bytes"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// shellScript is a command an agent ran, read as the script it is: its
// statements, each said on one line, and the whole laid out as a person
// would write it, one statement a line and the bodies of its loops
// indented, where the agent wrote it on one line.
type shellScript struct {
	Statements []string
	Tidy       string
}

// readShell reads cmd as a script of bash, or of zsh where bash cannot;
// ok is false for one neither reads.
func readShell(cmd string) (shellScript, bool) {
	var f *syntax.File
	for _, lang := range []syntax.LangVariant{syntax.LangBash, syntax.LangZsh} {
		parsed, err := syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(cmd), "")
		if err == nil {
			f = parsed
			break
		}
	}
	if f == nil || len(f.Stmts) == 0 {
		return shellScript{}, false
	}
	printer := syntax.NewPrinter(syntax.Indent(2))
	var whole bytes.Buffer
	if printer.Print(&whole, f) != nil {
		return shellScript{}, false
	}
	script := shellScript{Tidy: strings.TrimRight(whole.String(), "\n")}
	for _, st := range f.Stmts {
		var b bytes.Buffer
		if printer.Print(&b, st) != nil {
			return shellScript{}, false
		}
		script.Statements = append(script.Statements, statementLine(b.String()))
	}
	return script, true
}

// statementLine is a statement as printed, on one line: a statement of
// one line as it is, one of several its first line and its last, the
// body between them left out, as "while read f; do … done".
func statementLine(printed string) string {
	lines := strings.Split(strings.TrimRight(printed, "\n"), "\n")
	first := strings.TrimSpace(lines[0])
	if len(lines) == 1 {
		return first
	}
	return first + " … " + strings.TrimSpace(lines[len(lines)-1])
}
