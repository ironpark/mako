package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCompletionGeneratesAllShells(t *testing.T) {
	cases := []struct {
		arg      string
		contains []string
	}{
		{
			arg: "bash",
			contains: []string{
				"_mako_completions()",
				"complete -o default -F _mako_completions mako",
				"whoami",
				"completion",
				"nushell",
			},
		},
		{
			arg: "zsh",
			contains: []string{
				"#compdef mako",
				"_mako()",
				"compdef _mako mako",
				"whoami",
				"powershell",
			},
		},
		{
			arg: "fish",
			contains: []string{
				"complete -c mako",
				"__fish_use_subcommand",
				"__fish_seen_subcommand_from daemon",
				"whoami",
				"nushell",
			},
		},
		{
			arg: "powershell",
			contains: []string{
				"Register-ArgumentCompleter -Native -CommandName mako",
				"CompletionResult",
				"whoami",
				"nushell",
			},
		},
		{
			arg: "pwsh",
			contains: []string{
				"Register-ArgumentCompleter -Native -CommandName mako",
			},
		},
		{
			arg: "nushell",
			contains: []string{
				`export extern "mako"`,
				`export extern "mako whoami"`,
				`export extern "mako completion"`,
				`nu-complete mako shells`,
			},
		},
		{
			arg: "nu",
			contains: []string{
				`export extern "mako"`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.arg, func(t *testing.T) {
			var out bytes.Buffer
			if err := completionCmd([]string{tc.arg}, &out); err != nil {
				t.Fatalf("completionCmd(%q): %v", tc.arg, err)
			}
			got := out.String()
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("completion(%q) missing %q", tc.arg, want)
				}
			}
			for _, cmd := range registeredCommandNames() {
				if !strings.Contains(got, cmd) {
					t.Errorf("completion(%q) missing command %q", tc.arg, cmd)
				}
			}
		})
	}
}

func TestCompletionScriptSyntax(t *testing.T) {
	shells := []struct {
		name string
		bin  string
		args []string
	}{
		{name: "bash", bin: "bash", args: []string{"-n"}},
		{name: "zsh", bin: "zsh", args: []string{"-n"}},
		{name: "fish", bin: "fish", args: []string{"-n"}},
	}

	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			bin, err := exec.LookPath(sh.bin)
			if err != nil {
				t.Skipf("%s not installed", sh.bin)
			}
			script, err := renderCompletion(sh.name)
			if err != nil {
				t.Fatalf("renderCompletion(%q): %v", sh.name, err)
			}
			cmd := exec.Command(bin, sh.args...)
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s %v failed: %v\n%s", sh.bin, sh.args, err, out)
			}
		})
	}
}

func TestCompletionErrorsAndHelp(t *testing.T) {
	for _, args := range [][]string{nil, {"-h"}, {"--help"}, {"help"}} {
		var out bytes.Buffer
		if err := completionCmd(args, &out); err != nil {
			t.Fatalf("completionCmd(%v) error: %v", args, err)
		}
		if !strings.Contains(out.String(), "Supported shells:") {
			t.Errorf("completionCmd(%v) output missing usage header: %q", args, out.String())
		}
	}

	var out bytes.Buffer
	if err := completionCmd([]string{"tcsh"}, &out); err == nil || !strings.Contains(err.Error(), "unsupported shell") {
		t.Fatalf("expected unsupported shell error, got %v", err)
	}
	if err := completionCmd([]string{"bash", "extra"}, &out); err == nil {
		t.Fatal("expected error for extra positional argument")
	}
}

// TestCompletionCatalogMatchesMainDispatch verifies every command handled in
// run() inside main.go is present in cliCommandCatalog.
func TestCompletionCatalogMatchesMainDispatch(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	var runFn *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "run" {
			runFn = fn
			break
		}
	}
	if runFn == nil {
		t.Fatal("run() not found in main.go")
	}

	dispatched := map[string]bool{}
	ast.Inspect(runFn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.EQL {
				if isArgsZero(node.X) {
					if s, ok := stringLit(node.Y); ok {
						dispatched[s] = true
					}
				}
			}
		case *ast.SwitchStmt:
			if isArgsZero(node.Tag) {
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					for _, expr := range cc.List {
						if s, ok := stringLit(expr); ok {
							dispatched[s] = true
						}
					}
				}
			}
		}
		return true
	})

	if len(dispatched) == 0 {
		t.Fatal("found no dispatched commands in run()")
	}

	registered := registeredCommandNames()
	for cmd := range dispatched {
		if !slices.Contains(registered, cmd) {
			t.Errorf("command %q is dispatched in main.go but missing from cliCommandCatalog", cmd)
		}
	}
	for _, cmd := range registered {
		if !dispatched[cmd] {
			t.Errorf("command %q is in cliCommandCatalog but not dispatched in main.go", cmd)
		}
	}
}

func isArgsZero(expr ast.Expr) bool {
	idx, ok := expr.(*ast.IndexExpr)
	if !ok {
		return false
	}
	ident, ok := idx.X.(*ast.Ident)
	if !ok || ident.Name != "args" {
		return false
	}
	lit, ok := idx.Index.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}

func stringLit(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}
