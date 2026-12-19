package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A command says how what it prints reads: the shapes below are those the
// agents' commands take most, as their sessions keep them.
func TestACommandSaysHowItsOutputReads(t *testing.T) {
	cases := []struct {
		cmd  string
		want outForm
	}{
		// Reads of a file, and runs of one, through the filters that pick
		// a part of them.
		{"sed -n 120,180p internal/app/gui/chat.go", outForm{Kind: outCode, Path: "internal/app/gui/chat.go", Start: 120}},
		{"cd /repo && sed -n '1,80p' a.go | head -40", outForm{Kind: outCode, Path: "a.go", Start: 1}},
		{"sed -n 60,150p internal/recipes/recipes.go | cut -c1-220", outForm{Kind: outCode, Path: "internal/recipes/recipes.go", Start: 60}},
		{"cat -n main.go | sed -n 40,60p", outForm{Kind: outCode, Path: "main.go", Numbered: true}},
		{"nl -ba main.go", outForm{Kind: outCode, Path: "main.go", Start: 1, Numbered: true}},
		{"head -n 30 go.mod", outForm{Kind: outCode, Path: "go.mod", Start: 1}},
		{"tail -n +30 f.go", outForm{Kind: outCode, Path: "f.go", Start: 30}},
		{"tail -20 f.go", outForm{Kind: outCode, Path: "f.go"}},
		{"cat a.go | grep -v '^$'", outForm{Kind: outCode, Path: "a.go"}},
		{"git show abc123:internal/x.go | sed -n 10,20p", outForm{Kind: outCode, Path: "internal/x.go", Start: 10}},
		{"sed -n 1,40p a.go; echo ---; sed -n 100,120p a.go", outForm{Kind: outCode, Path: "a.go"}},

		// Searches.
		{`grep -n "func " a.go`, outForm{Kind: outGrep, Path: "a.go", Mode: "content", Pattern: "func "}},
		{`grep -rn "Foo\|Bar" internal --include='*.go' | head -20`, outForm{Kind: outGrep, Mode: "content", Pattern: "Foo|Bar"}},
		{`rg -n -i todo src`, outForm{Kind: outGrep, Mode: "content", Pattern: "(?i)todo"}},
		{`grep -c foo *.go`, outForm{Kind: outGrep, Mode: "count", Pattern: "foo"}},
		{`grep -n Wait internal/x.go | sed -n 1,60p`, outForm{Kind: outGrep, Path: "internal/x.go", Mode: "content", Pattern: "Wait"}},
		{`git show abc:x.go | grep -n Foo`, outForm{Kind: outGrep, Path: "x.go", Mode: "content", Pattern: "Foo"}},
		{`for f in *.go; do grep -n TODO "$f"; done`, outForm{Kind: outGrep, Mode: "content", Pattern: "TODO"}},
		{`rg -l TODO`, outForm{Kind: outPaths}},

		// Diffs, and what git says of a change otherwise.
		{"git diff HEAD~1 -- a.go", outForm{Kind: outDiff}},
		{"git -C ../x show HEAD", outForm{Kind: outDiff}},
		{"diff -u a.txt b.txt", outForm{Kind: outDiff}},
		{"git diff --name-only main", outForm{Kind: outPaths}},
		{"git diff --stat", outForm{}},
		{"git show -s --format=%B HEAD", outForm{Kind: outLines}},
		{"git log --oneline -5", outForm{Kind: outLines}},
		{"git status --short", outForm{Kind: outPaths}},

		// Builds and tests: lines, whatever they look like.
		{"GOWORK=off go test ./... 2>&1 | tail -20", outForm{Kind: outLines}},
		{"timeout 30 go test ./x", outForm{Kind: outLines}},
		{"cargo build --release", outForm{Kind: outLines}},

		// What prints nothing.
		{"go test ./... > out.txt 2>&1", outForm{Kind: outQuiet}},
		{"cat > f.go <<'EOF'\npackage x\nEOF", outForm{Kind: outQuiet}},
		{"cd /repo && mkdir -p x", outForm{Kind: outQuiet}},

		// Reads run together: lines, never a table.
		{"sed -n 1,40p a.go; sed -n 1,40p b.go", outForm{Kind: outLines}},
		{"sed -n 1,40p a.go && grep -n Foo b.go", outForm{Kind: outLines}},

		// Tables, JSON, paths.
		{"ps aux | head", outForm{Kind: outTabular}},
		{"ls -la", outForm{Kind: outTabular}},
		{"ls internal", outForm{Kind: outPaths}},
		{"gh pr list --json number,title", outForm{Kind: outJSON}},
		{"gh pr list --json number --jq '.[].number'", outForm{}},
		{"gh run list --limit 3", outForm{Kind: outTabular}},
		{"go list -m -json golang.org/x/sys", outForm{Kind: outJSON}},
		{"jq . data.json", outForm{Kind: outJSON}},

		// What the command leaves unsaid.
		{"curl -s https://example.com/x", outForm{}},
		{"python3 - <<'EOF'\nprint(1)\nEOF", outForm{}},
		{"go test ./x | awk '{print $2}'", outForm{}},
		{`echo "unterminated`, outForm{}},
	}
	for _, c := range cases {
		if got := classifyOutput(c.cmd); got != c.want {
			t.Errorf("%s\n got %+v\nwant %+v", c.cmd, got, c.want)
		}
	}
}

// grep's basic syntax reads as Go's regexp, to mark what it matched.
func TestASearchsPatternMarksWhatItMatched(t *testing.T) {
	cases := []struct{ cmd, line, hit string }{
		{`grep -n "Foo\|Bar" a.go`, "x := Bar()", "Bar"},
		{`grep -n "f(x)" a.go`, "call f(x) now", "f(x)"},
		{`grep -F "a.b" a.go`, "a.b and axb", "a.b"},
		{`grep -i "todo" a.go`, "// TODO: this", "TODO"},
		{`rg "Foo|Bar" src`, "Foo here", "Foo"},
	}
	for _, c := range cases {
		re := regexp.MustCompile(classifyOutput(c.cmd).Pattern)
		if got := re.FindString(c.line); got != c.hit {
			t.Errorf("%s marks %q in %q, want %q", c.cmd, got, c.line, c.hit)
		}
	}
}

// Lines cat -n numbered give their numbers to the gutter.
func TestNumberedLinesGiveUpTheirNumbers(t *testing.T) {
	nums, text, ok := stripNumbers([]string{"    40\tfunc a() {", "    41\t", "    42\t}"})
	if !ok || strings.Join(nums, ",") != "40,41,42" || text[0] != "func a() {" || text[2] != "}" {
		t.Fatalf("nums %v text %q ok %v", nums, text, ok)
	}
	if _, _, ok := stripNumbers([]string{"func a() {", "}"}); ok {
		t.Fatal("lines with no numbers read as numbered")
	}
}

// A file's lines that line up like a table's read as its code, numbered
// from where the read started, not as a table.
func TestAReadOfCodeShowsAsCodeNotATable(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", State: protocol.StateRunning}})
	msg := &protocol.ChatMessage{Role: "tool", Tool: "Bash", Kind: protocol.ToolShell,
		Text:   `{"command":"sed -n 120,123p internal/app/x.go"}`,
		Result: "\tPID   int    `json:\"pid\"`\n\tName  string `json:\"name\"`\n\tCPU   float  `json:\"cpu\"`\n\tRSS   int    `json:\"rss\"`"}
	p := ggui.ProbeBuilder(func() ggui.Widget { return commandOutput(m, "s", msg, "sed -n 120,123p internal/app/x.go", "") }, ggui.Sz(700, 400))
	defer p.Close()
	p.Frame()
	page := p.Semantics().String()
	if _, ok := p.Semantics().Find(ggui.RoleRadio, T("Code")); !ok {
		if !strings.Contains(page, T("Code")) {
			t.Fatalf("the read does not show as code:\n%s", page)
		}
	}
	if strings.Contains(page, T("Table")) {
		t.Fatalf("the read shows as a table:\n%s", page)
	}
	if !strings.Contains(page, "120") || !strings.Contains(page, "123") {
		t.Fatalf("the lines are not numbered from where the read started:\n%s", page)
	}
}

// Reading a command never fails, and reads it the same each time.
func FuzzClassifyOutput(f *testing.F) {
	for _, s := range []string{"sed -n 1,2p a.go | head", "grep -rn x . | sort | uniq", "for f in *; do cat $f; done > o", "git show a:b | grep -n c", "(cd x && ls -l) | column -t", "a <<EOF\nb\nEOF", "x=1; y=$(z)", "if a; then b; else c; fi | tail -n +3"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, cmd string) {
		if a, b := classifyOutput(cmd), classifyOutput(cmd); a != b {
			t.Fatalf("%q read %+v, then %+v", cmd, a, b)
		}
	})
}
