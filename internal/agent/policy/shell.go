package policy

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"
)

// shellLangs are the shells a command line is read as. Agents run their
// commands with bash or zsh, the user's own shell among them, and a line
// is only as simple as the less simple reading of it.
var shellLangs = []syntax.LangVariant{syntax.LangBash, syntax.LangZsh}

// maxShellDepth is how many times over eval, sh -c and what a shell is
// given to read are read into.
const maxShellDepth = 4

// shellCommands are the commands a command line runs, as bash and zsh read
// it: each command of a list, a pipeline, a subshell, a function or a
// control structure, of a substitution in double quotes or out of them,
// those eval, trap and sh -c are given to run, those find -exec runs, and
// those a shell reads from a here-document, a here-string, or an echo,
// printf or cat piped to it. Each is there as the line spells it, as its
// words read without their quotes, and without a wrapper such as env, sudo
// or nohup in front of it.
//
// bare are those named by a path, named without it: rm -rf x for
// /bin/rm -rf x. They are for deny patterns alone: ./ls is not the ls an
// allow pattern vouches for.
//
// simple is false for a line that is more than plain commands joined by
// newlines, ;, &, &&, || or |, each of plain words: text, or text in single
// or double quotes. A substitution, an expansion ($'...' among them), an
// assignment, a redirection, a comment, a control structure, an indirect
// execution (eval, trap, a subshell such as sh/bash/zsh/fish, find -exec, or a
// command wrapper such as env/sudo/xargs/timeout/exec) or a line either shell
// cannot read makes it more. An allow pattern vouches only for a simple line; a deny
// pattern reads the commands found in any line, though it cannot read what
// an expansion leaves until it runs.
func shellCommands(line string) (cmds, bare []string, simple bool) {
	r := shellReader{seen: map[string]bool{}, scripts: map[string]int{}}
	simple = r.read(line, 0)
	return r.cmds, unique(r.bare), simple
}

type shellReader struct {
	cmds []string
	bare []string
	seen map[string]bool
	// scripts are the scripts read, and how deep each was.
	scripts map[string]int
}

// add adds c, its whitespace collapsed, unless it is blank or there.
func (r *shellReader) add(c string) {
	c = strings.Join(strings.Fields(c), " ")
	if c != "" && !r.seen[c] {
		r.seen[c] = true
		r.cmds = append(r.cmds, c)
	}
}

// addWords adds the command of words argv, and its bare name.
func (r *shellReader) addWords(argv []string) {
	r.add(strings.Join(argv, " "))
	if len(argv) > 0 && strings.Contains(argv[0], "/") {
		bare := path.Base(argv[0]) + " " + strings.Join(argv[1:], " ")
		r.bare = append(r.bare, strings.Join(strings.Fields(bare), " "))
	}
}

// script adds the commands script runs, one a line read depth times into
// scripts runs in turn.
func (r *shellReader) script(script string, depth int) {
	if depth >= maxShellDepth {
		return
	}
	if at, ok := r.scripts[script]; ok && at <= depth {
		return
	}
	r.scripts[script] = depth
	r.read(script, depth+1)
}

// read adds the commands line runs, read depth times into scripts it runs
// already, and says whether it is simple, those it runs that way too.
func (r *shellReader) read(line string, depth int) (simple bool) {
	simple = true
	walkStmt := func(st *syntax.Stmt) {
		readers := commandReaders(line, st)
		reads := func(from, to syntax.Pos) bool {
			i, _ := slices.BinarySearch(readers, from.Offset())
			return i < len(readers) && readers[i] < to.Offset()
		}
		var piped uint // where the last pipe a shell reads commands from is
		if !plainStmt(st) {
			simple = false
		}
		syntax.Walk(st, func(n syntax.Node) bool {
			if _, ok := n.(*syntax.Comment); ok {
				simple = false
			}
			if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 0 && !r.call(line, call, depth) {
				simple = false
			}
			switch n := n.(type) {
			case *syntax.Stmt:
				if texts := heredocs(line, n); len(texts) > 0 && n.Cmd != nil && reads(n.Cmd.Pos(), n.Cmd.End()) {
					for _, script := range texts {
						r.script(script, depth)
					}
				}
			case *syntax.BinaryCmd:
				// A pipeline's last pipe is its outermost: once a shell reads
				// what it carries, the pipes before it carry nothing more.
				if at := n.OpPos.Offset(); (n.Op == syntax.Pipe || n.Op == syntax.PipeAll) && at > piped && reads(n.OpPos, n.Y.End()) {
					piped = at
					for _, script := range writtenTexts(line, n.X) {
						r.script(script, depth)
					}
				}
			}
			return true
		})
	}
	for _, lang := range shellLangs {
		p := syntax.NewParser(syntax.Variant(lang), syntax.KeepComments(true))
		if f, err := p.Parse(strings.NewReader(line), ""); err == nil {
			if len(f.Last) > 0 {
				simple = false
			}
			for _, st := range f.Stmts {
				walkStmt(st)
			}
			continue
		}
		// A shell runs each line it read before one it cannot read, so
		// the statements read before an error are read as well.
		simple = false
		ep := syntax.NewParser(syntax.Variant(lang), syntax.KeepComments(true))
		for st, err := range ep.StmtsSeq(strings.NewReader(line)) {
			if err != nil {
				break
			}
			walkStmt(st)
		}
	}
	return simple
}

// call adds the command call runs, and those it has wrappers, eval, trap, find
// or a shell run; false for any such invocation so allow rules never
// auto-approve indirect execution.
func (r *shellReader) call(line string, call *syntax.CallExpr, depth int) bool {
	r.add(source(line, call))
	argv := callWords(line, call)
	r.addWords(argv)
	base := path.Base(argv[0])
	_, isWrapper := wrapperSpecs[base]
	if !isWrapper && !shells[base] && base != "eval" && base != "trap" && len(findExecs(argv)) == 0 {
		return true
	}
	r.inspectIndirect(argv, depth)
	return false
}

// callWords are the words of call, as the shell reads them.
func callWords(line string, call *syntax.CallExpr) []string {
	argv := make([]string, len(call.Args))
	for i, w := range call.Args {
		argv[i] = wordText(line, w)
	}
	return argv
}

// inspectIndirect extracts wrapped commands and nested shell/eval scripts so
// deny rules see them, even when unrecognized wrapper options appear.
func (r *shellReader) inspectIndirect(argv []string, depth int) {
	candidates, unknownOpt := unwrapAll(argv)
	for _, u := range candidates {
		if len(u) == 0 {
			continue
		}
		r.addWords(u)
		if depth < maxShellDepth {
			for _, cmd := range findExecs(u) {
				r.inspectIndirect(cmd, depth+1)
			}
		}
		for _, script := range nestedScripts(u) {
			r.script(script, depth)
		}
	}
	if !unknownOpt || depth >= maxShellDepth {
		return
	}
	// Conservative fallback when an unrecognized wrapper option appeared:
	// scan remaining arguments for nested shells, eval, or inner wrappers so
	// deny rules cannot be bypassed by unknown options.
	for i := 1; i < len(argv); i++ {
		b := path.Base(argv[i])
		if b == "eval" || shells[b] {
			for _, script := range nestedScripts(argv[i:]) {
				r.script(script, depth)
			}
			continue
		}
		if _, ok := wrapperSpecs[b]; ok {
			for _, u := range unwrapSingle(argv[i:]) {
				if len(u) == 0 {
					continue
				}
				r.addWords(u)
				for _, script := range nestedScripts(u) {
					r.script(script, depth)
				}
			}
		}
	}
}

// findExecs are the commands argv, a find, runs for what it finds.
func findExecs(argv []string) [][]string {
	if len(argv) == 0 || path.Base(argv[0]) != "find" {
		return nil
	}
	var cmds [][]string
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
			from := i + 1
			for i = from; i < len(argv) && argv[i] != ";" && !(argv[i] == "+" && argv[i-1] == "{}"); i++ {
			}
			if i > from {
				cmds = append(cmds, argv[from:i])
			}
		}
	}
	return cmds
}

// commandReaders are where in line the shells of n that read their commands
// from their input are, in order.
func commandReaders(line string, n syntax.Node) []uint {
	var at []uint
	syntax.Walk(n, func(n syntax.Node) bool {
		if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			candidates, _ := unwrapAll(callWords(line, call))
			if slices.ContainsFunc(candidates, func(argv []string) bool {
				_, stdin := shellScripts(argv)
				return stdin
			}) {
				at = append(at, call.Args[0].Pos().Offset())
			}
		}
		return true
	})
	slices.Sort(at)
	return at
}

// heredocs are the texts st's here-documents and here-strings hold.
func heredocs(line string, st *syntax.Stmt) []string {
	var texts []string
	for _, rd := range st.Redirs {
		switch {
		case rd.Hdoc != nil:
			texts = append(texts, source(line, rd.Hdoc))
		case rd.Op == syntax.WordHdoc && rd.Word != nil:
			texts = append(texts, wordText(line, rd.Word))
		}
	}
	return texts
}

// writtenTexts are the texts n may write to its output, where the line
// spells them: those its echo, print and printf are given, and those of its
// here-documents, which cat writes on.
func writtenTexts(line string, n syntax.Node) []string {
	var texts []string
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Stmt:
			texts = append(texts, heredocs(line, n)...)
		case *syntax.CallExpr:
			candidates, _ := unwrapAll(callWords(line, n))
			for _, argv := range candidates {
				if len(argv) < 2 {
					continue
				}
				switch args := argv[1:]; path.Base(argv[0]) {
				case "echo", "print":
					for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "neErR-") == "" {
						args = args[1:]
					}
					// Some read the escapes in it, some with -e alone.
					text := strings.Join(args, " ")
					texts = append(texts, text)
					if strings.Contains(text, `\`) {
						texts = append(texts, ansiC(text))
					}
				case "printf":
					if args[0] == "--" {
						args = args[1:]
					}
					texts = append(texts, printfText(args))
				}
			}
		}
		return true
	})
	return texts
}

// printfText is what printf writes of args, its format and what fills it:
// each conversion as its argument reads, the format over again while
// arguments are left.
func printfText(args []string) string {
	if len(args) == 0 {
		return ""
	}
	format, args := ansiC(args[0]), args[1:]
	var b strings.Builder
	for {
		left := len(args)
		for i := 0; i < len(format); i++ {
			if format[i] != '%' || i+1 == len(format) {
				b.WriteByte(format[i])
				continue
			}
			i++
			if format[i] == '%' {
				b.WriteByte('%')
				continue
			}
			for i < len(format)-1 && strings.IndexByte("0123456789.-+ #'", format[i]) >= 0 {
				i++
			}
			if len(args) == 0 {
				continue
			}
			if format[i] == 'b' {
				b.WriteString(ansiC(args[0]))
			} else {
				b.WriteString(args[0])
			}
			args = args[1:]
		}
		if len(args) == 0 || len(args) == left {
			return b.String()
		}
	}
}

// plainStmt says st is a plain command, or plain commands joined by &&,
// || or |, with no redirection or comment.
func plainStmt(st *syntax.Stmt) bool {
	if st.Negated || st.Coprocess || st.Disown || len(st.Redirs) > 0 || len(st.Comments) > 0 {
		return false
	}
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		return len(c.Assigns) == 0 && len(c.Args) > 0 && !slices.ContainsFunc(c.Args, func(w *syntax.Word) bool { return !plainWord(w) })
	case *syntax.BinaryCmd:
		return (c.Op == syntax.AndStmt || c.Op == syntax.OrStmt || c.Op == syntax.Pipe) && plainStmt(c.X) && plainStmt(c.Y)
	}
	return false
}

// plainWord says w is text, or text in single or double quotes, which no
// shell expands into anything it runs.
func plainWord(w *syntax.Word) bool {
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
		case *syntax.SglQuoted:
			if p.Dollar {
				return false
			}
		case *syntax.DblQuoted:
			if p.Dollar || slices.ContainsFunc(p.Parts, func(q syntax.WordPart) bool { _, lit := q.(*syntax.Lit); return !lit }) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// source is the text of line that n spans.
func source(line string, n syntax.Node) string {
	from, to := int(n.Pos().Offset()), int(n.End().Offset())
	if from < 0 || to > len(line) || from > to {
		return ""
	}
	return line[from:to]
}

// wordText is w as the shell reads it, its quotes gone; of what it
// expands, the text that spells it.
func wordText(line string, w *syntax.Word) string {
	var b strings.Builder
	for _, part := range w.Parts {
		partText(&b, line, part, false)
	}
	return b.String()
}

func partText(b *strings.Builder, line string, part syntax.WordPart, quoted bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		b.WriteString(unescape(p.Value, quoted))
	case *syntax.SglQuoted:
		if p.Dollar {
			b.WriteString(ansiC(p.Value))
		} else {
			b.WriteString(p.Value)
		}
	case *syntax.DblQuoted:
		for _, q := range p.Parts {
			partText(b, line, q, true)
		}
	default:
		b.WriteString(source(line, p))
	}
}

// unescape is s with the backslashes the shell removes removed: before any
// rune out of quotes, and in double quotes before $, `, " and \.
func unescape(s string, quoted bool) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '\\' && i+1 < len(rs) && (!quoted || strings.ContainsRune("$`\"\\", rs[i+1])) {
			i++
		}
		b.WriteRune(rs[i])
	}
	return b.String()
}

// ansiEscapes are the escapes of $'...' that stand for one rune.
var ansiEscapes = map[byte]string{
	'a': "\a", 'b': "\b", 'e': "\x1b", 'E': "\x1b", 'f': "\f", 'n': "\n",
	'r': "\r", 't': "\t", 'v': "\v", '\\': `\`, '\'': "'", '"': `"`, '?': "?",
}

// ansiC is the text of $'s', its escapes read as bash reads them.
func ansiC(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		if r, ok := ansiEscapes[s[i]]; ok {
			b.WriteString(r)
			continue
		}
		// \xHH, \uHHHH, \UHHHHHHHH, and \NNN in octal.
		base, digits, from := 16, 0, i+1
		switch s[i] {
		case 'x':
			digits = 2
		case 'u':
			digits = 4
		case 'U':
			digits = 8
		default:
			base, digits, from = 8, 3, i
		}
		to := from
		for to < len(s) && to-from < digits && isDigit(s[to], base) {
			to++
		}
		if to == from {
			b.WriteByte('\\')
			b.WriteByte(s[i])
			continue
		}
		n, _ := strconv.ParseUint(s[from:to], base, 32)
		if s[i] == 'u' || s[i] == 'U' {
			b.WriteRune(rune(n))
		} else {
			b.WriteByte(byte(n))
		}
		i = to - 1
	}
	return b.String()
}

// isDigit says c is a digit of base 8 or 16.
func isDigit(c byte, base int) bool {
	if base == 8 {
		return '0' <= c && c <= '7'
	}
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// wrapperSpec describes the option grammar of a command wrapper that runs
// another command after its own options.
type wrapperSpec struct {
	shortVal  string   // short option letters that take a required argument
	shortFlag string   // short option letters that take no separate argument
	longVal   []string // long options (with "--") that take a required argument
	longFlag  []string // long options (with "--") that take no separate argument
	assigns   bool     // accepts NAME=value before the wrapped command
	duration  bool     // takes one positional duration argument before the command (timeout)
}

// wrapperSpecs are commands that run the command their words name after their
// own options.
var wrapperSpecs = map[string]wrapperSpec{
	"builtin": {},
	"command": {shortFlag: "pvV"},
	"exec":    {shortVal: "a", shortFlag: "cl"},
	// zsh's own, which turn its globbing and its corrections off.
	"noglob":    {},
	"nocorrect": {},
	"setsid": {
		shortFlag: "cfwhV",
		longFlag:  []string{"--ctty", "--fork", "--wait", "--help", "--version"},
	},
	"caffeinate": {shortVal: "tw", shortFlag: "dimsu"},
	"nohup":      {longFlag: []string{"--help", "--version"}},
	"time": {
		shortVal:  "fo",
		shortFlag: "apvhl",
		longVal:   []string{"--format", "--output"},
		longFlag:  []string{"--append", "--portability", "--verbose", "--quiet", "--help", "--version"},
	},
	"env": {
		shortVal:  "uCSPa",
		shortFlag: "iv0",
		longVal:   []string{"--unset", "--chdir", "--split-string", "--argv0"},
		longFlag: []string{
			"--ignore-environment", "--null", "--debug", "--help", "--version",
			"--block-signal", "--default-signal", "--ignore-signal", "--list-signal-handling",
		},
		assigns: true,
	},
	"nice": {
		shortVal: "n",
		longVal:  []string{"--adjustment"},
		longFlag: []string{"--help", "--version"},
	},
	"timeout": {
		shortVal:  "ks",
		shortFlag: "fv",
		longVal:   []string{"--kill-after", "--signal"},
		longFlag:  []string{"--foreground", "--preserve-status", "--verbose", "--help", "--version"},
		duration:  true,
	},
	"stdbuf": {
		shortVal: "ioe",
		longVal:  []string{"--input", "--output", "--error"},
		longFlag: []string{"--help", "--version"},
	},
	"xargs": {
		shortVal:  "ILnPdEsaJRS",
		shortFlag: "0oprtvxiel",
		longVal:   []string{"--replace", "--max-args", "--max-procs", "--max-lines", "--max-chars", "--delimiter", "--eof", "--arg-file"},
		longFlag:  []string{"--null", "--open-tty", "--interactive", "--no-run-if-empty", "--verbose", "--exit", "--show-limits", "--process-slot-var", "--help", "--version"},
	},
	"sudo": {
		shortVal:  "ugCDhprtTURac",
		shortFlag: "AbBEeHhIiKklnPSsvV",
		longVal: []string{
			"--user", "--group", "--close-from", "--chdir", "--host", "--prompt",
			"--role", "--type", "--command-timeout", "--other-user", "--chroot",
			"--auth-type", "--login-class",
		},
		longFlag: []string{
			"--askpass", "--background", "--bell", "--preserve-env", "--edit",
			"--set-home", "--help", "--login", "--remove-timestamp", "--reset-timestamp",
			"--list", "--non-interactive", "--preserve-groups", "--stdin", "--shell",
			"--validate", "--version",
		},
		assigns: true,
	},
	"doas": {
		shortVal:  "uCa",
		shortFlag: "Lns",
	},
}

const (
	maxEnvSplits      = 8
	maxUnwrapBranches = 8
)

// unwrapAll returns the possible underlying commands after stripping wrapper
// commands and their options from argv. When an unrecognized option without
// '=' appears, it conservatively explores both 0-arg and 1-arg interpretations
// (bounded by maxUnwrapBranches) and reports sawUnknown = true.
func unwrapAll(argv []string) ([][]string, bool) {
	return unwrapWalk(argv, maxUnwrapBranches)
}

// unwrapSingle runs unwrapWalk without branching, used by the conservative
// fallback scan on inner wrappers.
func unwrapSingle(argv []string) [][]string {
	out, _ := unwrapWalk(argv, 0)
	return out
}

func unwrapWalk(argv []string, branchLimit int) ([][]string, bool) {
	var out [][]string
	seen := map[string]bool{}
	addOut := func(u []string) {
		key := strings.Join(u, "\x00")
		if !seen[key] {
			seen[key] = true
			out = append(out, u)
		}
	}
	branches := 0
	sawUnknown := false
	hitCap := false

	var step func(args []string, envSplits int, greedyUnknown bool)
	step = func(args []string, envSplits int, greedyUnknown bool) {
		for len(args) > 0 {
			w := path.Base(args[0])
			spec, ok := wrapperSpecs[w]
			if !ok {
				break
			}
			args = args[1:]
			for len(args) > 0 {
				a := args[0]
				if a == "--" {
					args = args[1:]
					break
				}
				if w == "env" && a == "-" {
					args = args[1:]
					continue
				}
				if w == "nice" && len(a) > 1 && (a[0] == '-' || a[0] == '+') && isAllDigits(a[1:]) {
					args = args[1:]
					continue
				}
				if strings.HasPrefix(a, "--") {
					args = args[1:]
					name, val, hasEq := strings.Cut(a, "=")
					if w == "env" && name == "--split-string" {
						if !hasEq && len(args) > 0 {
							val, args = args[0], args[1:]
						}
						if envSplits < maxEnvSplits {
							envSplits++
							args = slices.Concat(splitEnvString(val), args)
						}
						continue
					}
					if hasEq {
						continue
					}
					if slices.Contains(spec.longVal, name) {
						if len(args) > 0 {
							args = args[1:]
						}
						continue
					}
					if !slices.Contains(spec.longFlag, name) {
						sawUnknown = true
						if len(args) > 0 {
							if greedyUnknown {
								args = args[1:]
							} else if branches < branchLimit {
								branches++
								alt := slices.Concat([]string{w}, args[1:])
								step(alt, envSplits, false)
							} else {
								hitCap = true
							}
						}
					}
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					args = args[1:]
					unknownShort := false
					tookVal := false
					for j := 1; j < len(a); j++ {
						ch := a[j]
						if strings.IndexByte(spec.shortVal, ch) >= 0 {
							tookVal = true
							var val string
							if j+1 < len(a) {
								val = a[j+1:]
							} else if len(args) > 0 {
								val, args = args[0], args[1:]
							}
							if w == "env" && ch == 'S' && envSplits < maxEnvSplits {
								envSplits++
								args = slices.Concat(splitEnvString(val), args)
							}
							break
						}
						if strings.IndexByte(spec.shortFlag, ch) < 0 {
							unknownShort = true
						}
					}
					if unknownShort && !tookVal {
						sawUnknown = true
						if len(args) > 0 {
							if greedyUnknown {
								args = args[1:]
							} else if branches < branchLimit {
								branches++
								alt := slices.Concat([]string{w}, args[1:])
								step(alt, envSplits, false)
							} else {
								hitCap = true
							}
						}
					}
					continue
				}
				if spec.assigns && isAssign(a) {
					args = args[1:]
					continue
				}
				break
			}
			if spec.duration && len(args) > 0 {
				args = args[1:]
			}
		}
		addOut(args)
	}

	step(argv, 0, false)
	if hitCap {
		step(argv, 0, true)
	}
	return out, sawUnknown
}

// isAllDigits reports whether s is a non-empty string of ASCII digits.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// splitEnvString splits the argument to env -S into words, handling single
// quotes, double quotes, and backslash escapes.
func splitEnvString(s string) []string {
	var args []string
	var cur strings.Builder
	inWord := false
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			} else if c == '\\' && i+1 < len(s) {
				i++
				if s[i] == '_' {
					cur.WriteByte(' ')
				} else {
					cur.WriteByte(s[i])
				}
			} else {
				cur.WriteByte(c)
			}
		case c == '\'':
			inSingle = true
			inWord = true
		case c == '"':
			inDouble = true
			inWord = true
		case c == '\\' && i+1 < len(s):
			i++
			if s[i] == '_' {
				if inWord {
					args = append(args, cur.String())
					cur.Reset()
					inWord = false
				}
			} else {
				cur.WriteByte(s[i])
				inWord = true
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		args = append(args, cur.String())
	}
	return args
}

// isAssign says a is NAME=value.
func isAssign(a string) bool {
	name, _, ok := strings.Cut(a, "=")
	return ok && name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) && !unicode.IsDigit(rune(name[0]))
}

// shells are the shells whose -c runs the script after it.
var shells = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
	"ksh93": true, "mksh": true, "ash": true, "fish": true, "csh": true,
	"tcsh": true, "rbash": true, "rksh": true, "rzsh": true,
}

func shellTakesLongVal(sh, name string) bool {
	switch name {
	case "--rcfile", "--init-file":
		return true
	}
	if sh == "fish" {
		switch name {
		case "--profile", "--profile-startup", "--debug", "--debug-output", "--features":
			return true
		}
	}
	return false
}

func shellKnownLongFlag(sh, name string) bool {
	switch name {
	case "--debug", "--debugger", "--dump-po-strings", "--dump-strings",
		"--help", "--login", "--noediting", "--noprofile", "--norc",
		"--posix", "--pretty-print", "--protected", "--restricted",
		"--verbose", "--version", "--wordexp":
		return true
	}
	if sh == "fish" {
		switch name {
		case "--interactive", "--no-config", "--no-execute", "--private",
			"--print-rusage-self", "--print-rusage-children":
			return true
		}
	}
	return false
}

// nestedScripts are the scripts argv has run as scripts of their own: eval's
// words, trap's action, or the script a shell's -c (or fish's --command/-C)
// names.
func nestedScripts(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	sh := path.Base(argv[0])
	if sh == "eval" {
		args := argv[1:]
		if len(args) > 0 && (args[0] == "--" || args[0] == "-") {
			args = args[1:]
		}
		if len(args) == 0 {
			return nil
		}
		return []string{strings.Join(args, " ")}
	}
	if sh == "trap" {
		args := argv[1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return nil
		}
		return args[:1]
	}
	scripts, _ := shellScripts(argv)
	return scripts
}

// shellScripts are the scripts argv, a shell, is given in its words, and
// whether it reads its commands from its input: with -s, or given neither a
// script nor a file of one.
func shellScripts(argv []string) (scripts []string, stdin bool) {
	if len(argv) == 0 || !shells[path.Base(argv[0])] {
		return nil, false
	}
	sh := path.Base(argv[0])
	addScript := func(s string) {
		if s != "" && !slices.Contains(scripts, s) {
			scripts = append(scripts, s)
		}
	}
	// operand reads the word after the options, "" for none.
	operand := func(a string, hasC bool) {
		switch {
		case hasC:
			addScript(a)
		case a == "" || a == "/dev/stdin":
			stdin = stdin || len(scripts) == 0
		}
	}
	var walk func(i int, hasC bool, branches *int)
	walk = func(i int, hasC bool, branches *int) {
		for ; i < len(argv); i++ {
			a := argv[i]
			switch {
			case a == "--" || a == "-":
				// Option terminator: the very next arg is the script when -c was given.
				if i+1 < len(argv) {
					operand(argv[i+1], hasC)
				} else {
					operand("", hasC)
				}
				return
			case strings.HasPrefix(a, "--"):
				name, val, hasEq := strings.Cut(a, "=")
				if sh == "fish" && (name == "--command" || name == "--init-command") {
					if hasEq {
						addScript(val)
					} else if i+1 < len(argv) {
						i++
						addScript(argv[i])
					}
					continue
				}
				if hasEq {
					continue
				}
				if shellTakesLongVal(sh, name) {
					i++ // consume option value
					continue
				}
				if !shellKnownLongFlag(sh, name) && *branches < maxUnwrapBranches && i+1 < len(argv) {
					*branches++
					walk(i+2, hasC, branches)
				}
			case (strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+")) && len(a) > 1:
				if sh == "fish" && a[0] == '-' {
					for j := 1; j < len(a); j++ {
						switch a[j] {
						case 'c', 'C':
							if j+1 < len(a) {
								addScript(a[j+1:])
								j = len(a)
							} else if i+1 < len(argv) {
								i++
								addScript(argv[i])
							}
						case 'p', 'd', 'o', 'f':
							if j+1 < len(a) {
								j = len(a)
							} else {
								i++
							}
						}
					}
					continue
				}
				if a == "-o" || a == "+o" || a == "-O" || a == "+O" {
					i++ // takes an option's name
					continue
				}
				for j := 1; j < len(a); j++ {
					ch := a[j]
					if ch == 'c' {
						hasC = true
					} else if ch == 's' {
						stdin = true
					} else if ch == 'o' || ch == 'O' {
						if sh == "zsh" && j+1 < len(a) {
							break
						}
						i++ // bash/POSIX consumes the next argument
					}
				}
			default:
				operand(a, hasC)
				return
			}
		}
		operand("", hasC)
	}
	branches := 0
	walk(1, false, &branches)
	return scripts, stdin
}
