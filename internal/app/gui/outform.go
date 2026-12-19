package gui

import (
	"encoding/json"
	"path"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/ironpark/ggrep/regexp"
)

// What a command prints is read first from the command: the agents run a
// command to read a file, to search, to diff, to list, to build, and pipe
// it through head, tail and grep to see a part of it. The command's form,
// read from its syntax, says how to show what it printed: as code of the
// file it read, numbered from the line it started at; as matches; as a
// diff; and so on. Only what the command leaves unsaid is guessed from the
// output itself (findTable, a JSON sniff).

// outKind is the form a command's output takes.
type outKind int

const (
	outUnknown outKind = iota // nothing the command says: guessed from the output
	outQuiet                  // nothing: its output goes to a file, or it prints none
	outCode                   // a file's lines, or a run of them
	outGrep                   // a search's matches
	outDiff                   // a unified diff
	outJSON                   // JSON
	outTabular                // a table, as ps and ls -l print one
	outPaths                  // a path a line
	outLines                  // lines as they are, no table to guess: a build's progress, reads run together
)

// outForm is how a command's output reads.
type outForm struct {
	Kind outKind
	// Path is the file read, for its language: outCode; the file searched,
	// for a search of one file: outGrep.
	Path string
	// Start is the number of the first line of the run read, 0 where the
	// command does not say: outCode.
	Start int
	// Numbered says the lines carry their numbers, as cat -n and nl print
	// them: outCode.
	Numbered bool
	// Mode is the search's mode, as readGrep takes it: outGrep.
	Mode string
	// Pattern is what the search looked for, to mark: outGrep.
	Pattern string
}

// classifyOutput reads cmd, a command as an agent ran it, for the form of
// what it prints.
func classifyOutput(cmd string) outForm {
	var f *syntax.File
	for _, lang := range []syntax.LangVariant{syntax.LangBash, syntax.LangZsh} {
		parsed, err := syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(cmd), "")
		if err == nil {
			f = parsed
			break
		}
	}
	if f == nil {
		return outForm{}
	}
	return combine(stmtForms(f.Stmts))
}

// printed is what one statement prints: its form, and whether it is a
// line or two of its own, as echo prints, about what the others print.
type printed struct {
	form  outForm
	minor bool
}

// combine is the form of what statements that run one after another print
// together: the form of the one that prints, or of several that print in
// one form; else nothing a single form says.
func combine(parts []printed) outForm {
	var major []outForm
	minor := false
	for _, p := range parts {
		switch {
		case p.form.Kind == outQuiet:
		case p.minor:
			minor = true
		default:
			major = append(major, p.form)
		}
	}
	if len(major) == 0 {
		if minor {
			return outForm{}
		}
		return outForm{Kind: outQuiet}
	}
	first := major[0]
	for _, f := range major[1:] {
		if f.Kind != first.Kind {
			// What several commands print, one after another, in forms of
			// their own: lines, and no table, unless one is anyone's guess.
			for _, m := range major {
				if m.Kind == outUnknown || m.Kind == outTabular {
					return outForm{}
				}
			}
			return outForm{Kind: outLines}
		}
		switch f.Kind {
		case outCode:
			// Runs of one file, one after another, read as its code; of
			// several, as lines.
			if f.Path != first.Path {
				return outForm{Kind: outLines}
			}
			first.Start, first.Numbered = 0, false
		case outJSON:
			return outForm{Kind: outLines} // two documents, one after another
		case outGrep:
			if f.Path != first.Path {
				first.Path = "" // the lines say their files
			}
		}
	}
	if minor && first.Kind == outCode {
		// A line said among the file's: its lines no longer count from
		// where the read started.
		first.Start, first.Numbered = 0, false
	}
	return first
}

func stmtForms(stmts []*syntax.Stmt) []printed {
	var out []printed
	for _, st := range stmts {
		out = append(out, stmtForm(st)...)
	}
	return out
}

// stmtForm is what a statement prints, as the statements it is made of.
func stmtForm(st *syntax.Stmt) []printed {
	if st == nil || st.Cmd == nil {
		return nil
	}
	if stdoutToFile(st.Redirs) {
		return []printed{{form: outForm{Kind: outQuiet}}}
	}
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		return []printed{callForm(c)}
	case *syntax.BinaryCmd:
		switch c.Op {
		case syntax.Pipe, syntax.PipeAll:
			return []printed{pipeForm(pipeline(c))}
		default: // && and ||: each side prints, as it runs
			return append(stmtForm(c.X), stmtForm(c.Y)...)
		}
	case *syntax.Block:
		return stmtForms(c.Stmts)
	case *syntax.Subshell:
		return stmtForms(c.Stmts)
	case *syntax.TimeClause:
		return stmtForm(c.Stmt)
	case *syntax.IfClause:
		var out []printed
		for clause := c; clause != nil; clause = clause.Else {
			out = append(out, stmtForms(clause.Cond)...)
			out = append(out, stmtForms(clause.Then)...)
		}
		return out
	case *syntax.ForClause:
		return []printed{repeated(combine(stmtForms(c.Do)))}
	case *syntax.WhileClause:
		return []printed{repeated(combine(append(stmtForms(c.Cond), stmtForms(c.Do)...)))}
	case *syntax.FuncDecl, *syntax.DeclClause, *syntax.ArithmCmd, *syntax.TestClause, *syntax.LetClause:
		return []printed{{form: outForm{Kind: outQuiet}}}
	}
	return []printed{{}}
}

// repeated is what a loop prints, its body's form once for each turn: the
// lines of a file run on after another's, the rest as they are.
func repeated(f outForm) printed {
	if f.Kind == outCode {
		return printed{}
	}
	return printed{form: f}
}

// pipeline is the statements of a pipe, in order.
func pipeline(c *syntax.BinaryCmd) []*syntax.Stmt {
	var out []*syntax.Stmt
	for _, side := range []*syntax.Stmt{c.X, c.Y} {
		if b, ok := side.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) && len(side.Redirs) == 0 {
			out = append(out, pipeline(b)...)
		} else {
			out = append(out, side)
		}
	}
	return out
}

// pipeForm is what a pipe prints: what its first command prints, as each
// after it passes it on.
func pipeForm(stmts []*syntax.Stmt) printed {
	head := combine(stmtForm(stmts[0]))
	if head.Kind == outQuiet {
		head = outForm{} // its output went on, not to a file: as the next makes of it
	}
	for i, st := range stmts[1:] {
		last := i == len(stmts)-2
		if stdoutToFile(st.Redirs) {
			if last {
				return printed{form: outForm{Kind: outQuiet}}
			}
			continue
		}
		call, ok := st.Cmd.(*syntax.CallExpr)
		if !ok {
			head = outForm{}
			continue
		}
		head = filterForm(head, commandOf(call))
	}
	return printed{form: head}
}

// stdoutToFile reports whether redirs send a statement's output to a file,
// or away, so that it prints nothing to read.
func stdoutToFile(redirs []*syntax.Redirect) bool {
	out := false
	for _, r := range redirs {
		fd := "1"
		if r.N != nil {
			fd = r.N.Value
		}
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob:
			if fd == "1" {
				out = wordText(r.Word) != "/dev/stdout" && wordText(r.Word) != "/dev/stderr"
			}
		case syntax.RdrAll, syntax.AppAll:
			out = true
		case syntax.DplOut:
			if fd == "1" {
				out = false // to stderr, which the agent reads with it
			}
		}
	}
	return out
}

// call is a command as it reads: its name, without its folder, and its
// arguments, each as its literal text where it has one.
type call struct {
	name string
	args []string
}

// wrappers run the command after them, and print what it prints.
var wrappers = map[string]bool{"sudo": true, "env": true, "time": true, "command": true, "nice": true, "nohup": true, "exec": true, "xcrun": true, "caffeinate": true}

func commandOf(c *syntax.CallExpr) call {
	words := make([]string, len(c.Args))
	for i, w := range c.Args {
		words[i] = wordText(w)
	}
	for len(words) > 0 {
		name := path.Base(words[0])
		switch {
		case wrappers[name]:
			words = words[1:]
			for len(words) > 0 && (strings.HasPrefix(words[0], "-") || strings.Contains(words[0], "=")) {
				words = words[1:]
			}
			continue
		case name == "timeout" || name == "gtimeout":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				words = words[1:]
			}
			if len(words) > 0 {
				words = words[1:] // the duration
			}
			continue
		}
		return call{name: name, args: words[1:]}
	}
	return call{}
}

// wordText is a word's text where it is literal, quoted or not; with what
// it expands left as "$" and the rest of it.
func wordText(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	var b strings.Builder
	var part func(p syntax.WordPart)
	part = func(p syntax.WordPart) {
		switch p := p.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				part(q)
			}
		default:
			b.WriteString("$")
		}
	}
	for _, p := range w.Parts {
		part(p)
	}
	return b.String()
}

// callForm is what one command prints.
func callForm(c *syntax.CallExpr) printed {
	if len(c.Args) == 0 {
		return printed{form: outForm{Kind: outQuiet}} // assignments alone
	}
	cl := commandOf(c)
	switch cl.name {
	case "echo", "printf":
		return printed{minor: true}
	case "":
		return printed{}
	}
	return printed{form: producerForm(cl)}
}

// quiet are commands that print nothing worth a form, or nothing at all.
var quiet = map[string]bool{
	"cd": true, "export": true, "set": true, "unset": true, "source": true, ".": true, "mkdir": true, "rm": true,
	"cp": true, "mv": true, "chmod": true, "chown": true, "touch": true, "ln": true, "true": true, "false": true,
	"sleep": true, "wait": true, "trap": true, "alias": true, ":": true, "read": true, "local": true, "shift": true,
	"pkill": true, "kill": true, "killall": true, "open": true, "osascript": true, "clear": true, "rmdir": true,
}

// tables print a table of their own.
var tables = map[string]bool{
	"ps": true, "df": true, "lsof": true, "netstat": true, "ss": true, "free": true, "mount": true, "top": true,
	"vm_stat": true, "iostat": true, "w": true, "who": true, "last": true, "column": true,
}

// builds are build and test tools, and linters, whose progress is lines.
var builds = map[string]bool{
	"cargo": true, "npm": true, "pnpm": true, "yarn": true, "bun": true, "make": true, "gmake": true, "pytest": true,
	"gradle": true, "gradlew": true, "xcodebuild": true, "buf": true, "golangci-lint": true, "staticcheck": true,
	"tsc": true, "eslint": true, "prettier": true, "ruff": true, "mypy": true, "cmake": true, "ninja": true,
	"swift": true, "mvn": true, "dotnet": true, "flutter": true, "deno": true, "zig": true, "rustc": true,
	"brew": true, "pip": true, "pip3": true, "uv": true, "bazel": true, "just": true, "task": true,
}

// producerForm is what a command prints, as the first of a pipe or alone.
func producerForm(c call) outForm {
	flags, files := splitArgs(c.name, c.args)
	switch c.name {
	case "cat", "bat", "batcat", "less", "more", "nl":
		if len(files) != 1 {
			return outForm{}
		}
		return outForm{Kind: outCode, Path: files[0], Start: 1, Numbered: c.name == "nl" || flags.has('n')}
	case "head":
		if len(files) != 1 || flags.has('c') {
			return outForm{}
		}
		return outForm{Kind: outCode, Path: files[0], Start: 1}
	case "tail":
		if flags.has('f') || flags.has('F') {
			return outForm{Kind: outLines}
		}
		if len(files) != 1 || flags.has('c') {
			return outForm{}
		}
		return outForm{Kind: outCode, Path: files[0], Start: tailStart(c.args, 1)}
	case "sed":
		return sedForm(c.args, outForm{Kind: outCode, Start: 1}, true)
	case "grep", "egrep", "fgrep", "rg", "ag", "ack", "ugrep":
		return grepForm(c)
	case "diff", "colordiff":
		if flags.has('u') || flags.has('U') || flags.long("unified") {
			return outForm{Kind: outDiff}
		}
		return outForm{}
	case "find", "fd", "fdfind", "locate", "mdfind", "which", "where", "realpath", "readlink":
		return outForm{Kind: outPaths}
	case "ls", "eza", "exa", "lsd":
		if flags.has('l') {
			return outForm{Kind: outTabular}
		}
		if flags.has('1') || !flags.has('C') {
			return outForm{Kind: outPaths}
		}
		return outForm{}
	case "gofmt", "goimports":
		if flags.has('l') {
			return outForm{Kind: outPaths}
		}
		if flags.has('d') {
			return outForm{Kind: outDiff}
		}
		return outForm{}
	case "jq", "json_pp", "jless":
		if flags.has('r') || flags.has('j') {
			return outForm{}
		}
		return outForm{Kind: outJSON}
	case "go":
		return goForm(c.args)
	case "git":
		return gitForm(c.args)
	case "gh":
		return ghForm(c.args)
	case "docker", "podman", "kubectl":
		if len(c.args) > 0 && (c.args[0] == "ps" || c.args[0] == "images" || c.args[0] == "get" || c.args[0] == "top") {
			return outForm{Kind: outTabular}
		}
		return outForm{Kind: outLines}
	case "du":
		return outForm{Kind: outTabular}
	case "python", "python3":
		if len(c.args) >= 2 && c.args[0] == "-m" && c.args[1] == "json.tool" {
			return outForm{Kind: outJSON}
		}
		if len(c.args) >= 2 && c.args[0] == "-m" && c.args[1] == "pytest" {
			return outForm{Kind: outLines}
		}
		return outForm{}
	}
	switch {
	case quiet[c.name]:
		return outForm{Kind: outQuiet}
	case tables[c.name]:
		return outForm{Kind: outTabular}
	case builds[c.name]:
		return outForm{Kind: outLines}
	}
	return outForm{}
}

// filterForm is what f becomes through c, the next command of a pipe.
func filterForm(f outForm, c call) outForm {
	flags, _ := splitArgs(c.name, c.args)
	switch c.name {
	case "head":
		if flags.has('c') {
			return outForm{}
		}
		return f
	case "tail":
		if flags.has('c') {
			return outForm{}
		}
		if f.Kind == outCode {
			if f.Start > 0 && !f.Numbered {
				f.Start = tailStart(c.args, f.Start)
			}
		}
		return f
	case "cat", "less", "more", "tee":
		if c.name == "cat" && (flags.has('n') || flags.has('b')) && f.Kind == outCode {
			f.Numbered, f.Start = true, 1
		}
		return f
	case "nl":
		if f.Kind == outCode {
			f.Numbered, f.Start = true, 1
		}
		return f
	case "sed":
		switch f.Kind {
		case outCode:
			return sedForm(c.args, f, false)
		case outGrep, outPaths, outLines:
			// A run of the lines, or each line edited: in the form they were.
			if g := sedForm(c.args, outForm{Kind: outCode, Start: 1}, false); g.Kind == outCode {
				return f
			}
		}
		return outForm{}
	case "cut":
		// Lines cut to their first columns keep their form, and where
		// they start; fields picked out of them do not.
		if flags.has('c') || flags.has('b') {
			return f
		}
		return outForm{}
	case "grep", "egrep", "fgrep", "rg", "ag", "ugrep":
		switch f.Kind {
		case outGrep, outPaths, outLines:
			return f
		case outCode:
			// A file's lines picked out, no longer a run of them.
			if flags.has('n') {
				return outForm{Kind: outGrep, Path: f.Path, Mode: "content", Pattern: searchRegexp(c.name, flags, firstPattern(c.name, c.args))}
			}
			return outForm{Kind: outCode, Path: f.Path}
		}
		return outForm{}
	case "sort", "uniq":
		switch f.Kind {
		case outGrep, outPaths, outLines:
			return f
		}
		return outForm{}
	case "column":
		return outForm{Kind: outTabular}
	case "jq", "json_pp":
		if flags.has('r') {
			return outForm{}
		}
		return outForm{Kind: outJSON}
	case "python", "python3":
		if len(c.args) >= 2 && c.args[0] == "-m" && c.args[1] == "json.tool" {
			return outForm{Kind: outJSON}
		}
	case "xargs":
		if len(c.args) > 0 {
			return filterOfXargs(c)
		}
	}
	return outForm{}
}

// filterOfXargs is what xargs prints, as the command it runs on the lines
// given it does.
func filterOfXargs(c call) outForm {
	args := skipFlags(c.args, "-I", "-n", "-P", "-L")
	if len(args) == 0 {
		return outForm{}
	}
	f := producerForm(call{name: path.Base(args[0]), args: args[1:]})
	if f.Kind == outCode {
		return outForm{} // the lines of files it is given, run together
	}
	return f
}

// skipFlags is args from the first that is not a flag on, a flag of
// valued taking the word after it.
func skipFlags(args []string, valued ...string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		takes := slices.Contains(valued, args[0])
		args = args[1:]
		if takes && len(args) > 0 {
			args = args[1:]
		}
	}
	return args
}

// flagSet is a command's short flags, and its long ones.
type flagSet struct {
	short string
	longs []string
}

func (f flagSet) has(r rune) bool { return strings.ContainsRune(f.short, r) }

func (f flagSet) long(name string) bool {
	for _, l := range f.longs {
		if l == name || strings.HasPrefix(l, name+"=") {
			return true
		}
	}
	return false
}

// valueFlags are the short flags of a command that take the next word as
// their value, as head's -n 20 does.
var valueFlags = map[string]string{
	"head": "nc", "tail": "nc", "grep": "efmABCdD", "egrep": "efmABCdD", "fgrep": "efmABCdD", "git-grep": "efmABC",
	"rg": "egtTmABCMjr", "ag": "GmABC", "ugrep": "efmABC", "diff": "UxX", "colordiff": "UxX", "jq": "",
	"gh": "RLqtsAlBHwbe", "git": "nUCc", "find": "", "ls": "", "du": "dB", "docker": "f", "kubectl": "noclf",
}

// splitArgs sorts the args of command name into flags and the rest, files
// most likely: a word after a flag that takes one, as -n 20, is neither.
func splitArgs(name string, args []string) (flagSet, []string) {
	takes := valueFlags[name]
	var f flagSet
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			rest = append(rest, args[i+1:]...)
			return f, rest
		case strings.HasPrefix(a, "--"):
			f.longs = append(f.longs, strings.TrimPrefix(a, "--"))
		case strings.HasPrefix(a, "-") && len(a) > 1:
			body := a[1:]
			if n := strings.IndexFunc(body, func(r rune) bool { return r >= '0' && r <= '9' }); n == 0 {
				continue // -20: a count
			}
			f.short += body
			// A flag that takes a value takes the next word, or the rest
			// of this one.
			if len(body) == 1 && strings.Contains(takes, body) && i+1 < len(args) {
				i++
			}
		case a == "" || strings.HasPrefix(a, "$"):
		default:
			rest = append(rest, a)
		}
	}
	return f, rest
}

// tailStart is the first line tail's args print of a run starting at
// start: tail -n +N starts there; any other, nobody can say.
func tailStart(args []string, start int) int {
	for i, a := range args {
		v := ""
		switch {
		case a == "-n" && i+1 < len(args):
			v = args[i+1]
		case strings.HasPrefix(a, "-n") && len(a) > 2:
			v = a[2:]
		case strings.HasPrefix(a, "+"):
			v = a
		}
		if n, ok := strings.CutPrefix(v, "+"); ok {
			if k, err := strconv.Atoi(n); err == nil && k > 0 {
				return start + k - 1
			}
		}
	}
	return 0
}

// sedRange reads a sed script that prints a run of lines: "12,40p",
// "12p", "12,+5p", "12,$p".
var sedRange = regexp.MustCompile(`^(\d+)(?:,(?:\d+|\+\d+|\$))?p$`)

// sedForm is what sed prints with args of f, the lines it is given: with
// -n and a script that prints a run, that run; a script that edits, the
// lines edited; one it cannot read, nothing a form says. file says the
// lines are a file sed reads, which args name.
func sedForm(args []string, f outForm, file bool) outForm {
	quietN, inPlace := false, false
	var scripts, files []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-n" || a == "--quiet" || a == "--silent":
			quietN = true
		case a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place":
			inPlace = true
		case a == "-e" && i+1 < len(args):
			scripts = append(scripts, args[i+1])
			i++
		case a == "-E" || a == "-r":
		case strings.HasPrefix(a, "-") && len(a) > 1:
			if strings.Contains(a, "n") {
				quietN = true
			}
		case len(scripts) == 0:
			scripts = append(scripts, a)
		default:
			files = append(files, a)
		}
	}
	if inPlace {
		return outForm{Kind: outQuiet}
	}
	if file {
		if len(files) != 1 {
			return outForm{}
		}
		f.Path = files[0]
	}
	if len(scripts) != 1 {
		return outForm{}
	}
	script := strings.TrimSpace(scripts[0])
	if quietN {
		m := sedRange.FindStringSubmatch(script)
		if m == nil {
			return outForm{Kind: outCode, Path: f.Path}
		}
		n, _ := strconv.Atoi(m[1])
		if f.Start > 0 && !f.Numbered {
			f.Start += n - 1
		} else {
			f.Start = 0
		}
		return f
	}
	if strings.HasPrefix(script, "s") || strings.HasPrefix(script, "y") {
		return f // an edit of each line, the lines all there
	}
	return outForm{Kind: outCode, Path: f.Path}
}

// grepForm is what a search prints, as its flags ask.
func grepForm(c call) outForm {
	flags, rest := splitArgs(c.name, c.args)
	f := outForm{Kind: outGrep, Mode: "content", Pattern: firstPattern(c.name, c.args)}
	switch {
	case flags.has('l') || flags.has('L') || flags.long("files-with-matches") || flags.long("files") || flags.long("files-without-match"):
		return outForm{Kind: outPaths}
	case flags.has('c') || flags.long("count"):
		f.Mode = "count"
	}
	f.Pattern = searchRegexp(c.name, flags, f.Pattern)
	// The pattern is the first of the rest unless -e gave it.
	files := rest
	if !strings.Contains(flags.short, "e") && len(files) > 0 {
		files = files[1:]
	}
	if len(files) == 1 && !hasGlob(files[0]) && !flags.has('r') && !flags.has('R') && c.name != "rg" && c.name != "ag" {
		f.Path = files[0] // one file: its lines say no file
	}
	return f
}

func hasGlob(s string) bool { return strings.ContainsAny(s, "*?[") }

// searchRegexp is pattern, as search name took it with flags, written as
// Go's regexp reads it, to mark what matched: grep's basic syntax, where
// \| and \( are the operators and | and ( are themselves, turned about;
// a fixed string quoted; case ignored where the search ignored it.
func searchRegexp(name string, flags flagSet, pattern string) string {
	switch {
	case pattern == "":
		return ""
	case flags.has('F') || name == "fgrep" || flags.long("fixed-strings"):
		pattern = regexp.QuoteMeta(pattern)
	case (name == "grep" || name == "git-grep") && !flags.has('E') && !flags.has('P') && !flags.long("extended-regexp"):
		pattern = basicToExtended(pattern)
	}
	if flags.has('i') || flags.long("ignore-case") {
		pattern = "(?i)" + pattern
	}
	return pattern
}

// basicToExtended turns a basic regular expression into an extended one.
func basicToExtended(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\' && i+1 < len(p):
			n := p[i+1]
			if strings.IndexByte("|(){}+?", n) >= 0 {
				b.WriteByte(n)
			} else {
				b.WriteByte(c)
				b.WriteByte(n)
			}
			i++
		case strings.IndexByte("|(){}+?", c) >= 0:
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// firstPattern is the pattern a search's args give: -e's, or the first
// word that is not a flag.
func firstPattern(name string, args []string) string {
	for i, a := range args {
		if (a == "-e" || a == "--regexp") && i+1 < len(args) {
			return args[i+1]
		}
	}
	_, rest := splitArgs(name, args)
	if len(rest) > 0 {
		return rest[0]
	}
	return ""
}

// gitForm is what a git command prints.
func gitForm(args []string) outForm {
	args = skipFlags(args, "-C", "-c")
	if len(args) == 0 {
		return outForm{}
	}
	sub, rest := args[0], args[1:]
	flags, _ := splitArgs("git", rest)
	names := flags.long("name-only") || flags.long("name-status")
	stat := flags.long("stat") || flags.long("numstat") || flags.long("shortstat") || flags.long("summary")
	switch sub {
	case "diff":
		switch {
		case names:
			return outForm{Kind: outPaths}
		case stat:
			return outForm{}
		}
		return outForm{Kind: outDiff}
	case "show", "log", "stash":
		if sub == "show" {
			// git show REV:path is the file as it was then.
			for _, a := range rest {
				if rev, file, ok := strings.Cut(a, ":"); ok && rev != "" && file != "" && !strings.HasPrefix(a, "-") {
					return outForm{Kind: outCode, Path: file, Start: 1}
				}
			}
		}
		patch := flags.has('p') || flags.long("patch") || sub == "show"
		if flags.has('s') || flags.long("no-patch") || flags.long("quiet") {
			patch = false
		}
		if sub == "stash" {
			patch = len(rest) > 0 && rest[0] == "show" && patch
		}
		switch {
		case names:
			return outForm{Kind: outPaths}
		case stat:
			return outForm{}
		case flags.long("oneline") || !patch:
			return outForm{Kind: outLines}
		}
		return outForm{Kind: outDiff}
	case "ls-files", "ls-tree":
		return outForm{Kind: outPaths}
	case "grep":
		return grepForm(call{name: "git-grep", args: rest})
	case "status":
		if flags.has('s') || flags.long("short") || flags.long("porcelain") {
			return outForm{Kind: outPaths}
		}
		return outForm{}
	case "add", "commit", "push", "fetch", "pull", "checkout", "switch", "rebase", "merge", "tag", "worktree",
		"cherry-pick", "reset", "restore", "rm", "mv", "clone", "init", "am", "apply", "revert", "gc", "prune":
		return outForm{Kind: outLines}
	}
	return outForm{}
}

// ghForm is what a gh command prints.
func ghForm(args []string) outForm {
	flags, rest := splitArgs("gh", args)
	switch {
	case flags.long("jq") || flags.has('q') || flags.has('t') || flags.long("template"):
		return outForm{} // what the query makes of it
	case flags.long("json") && !flags.long("jq") && !flags.has('q') && !flags.has('t') && !flags.long("template"):
		return outForm{Kind: outJSON}
	case len(rest) >= 2 && rest[1] == "diff":
		return outForm{Kind: outDiff}
	case len(rest) >= 2 && rest[1] == "list":
		return outForm{Kind: outTabular}
	case len(rest) >= 1 && rest[0] == "api" && !flags.long("jq") && !flags.has('q'):
		return outForm{Kind: outJSON}
	}
	return outForm{}
}

// goForm is what a go command prints.
func goForm(args []string) outForm {
	if len(args) == 0 {
		return outForm{}
	}
	switch args[0] {
	case "test", "build", "vet", "install", "generate", "mod", "get", "run", "work", "clean", "fix", "tool":
		return outForm{Kind: outLines}
	case "list":
		for _, a := range args[1:] {
			if a == "-json" || a == "--json" || strings.HasPrefix(a, "-json=") {
				return outForm{Kind: outJSON}
			}
			if a == "-f" || strings.HasPrefix(a, "-f=") {
				return outForm{}
			}
		}
		return outForm{Kind: outPaths}
	case "doc", "version", "env":
		return outForm{}
	}
	return outForm{}
}

// sniffJSON reports whether output reads as JSON whole: an object or an
// array, as a command that says nothing of its output may print.
func sniffJSON(output string) bool {
	t := strings.TrimSpace(output)
	return (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Valid([]byte(t))
}
