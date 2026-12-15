package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCompletionGeneratesAllShells(t *testing.T) {
	cases := []struct {
		arg      string
		contains []string
		forbids  []string
	}{
		{
			arg: "bash",
			contains: []string{
				"_mako_completions()",
				"__complete",
				"-cur=\"$cur\"",
				"complete -F _mako_completions mako",
				"compgen -f",
				"compgen -d",
			},
			forbids: []string{
				"mapfile",
				"readarray",
				"declare -A",
				"${cur,,}",
				"complete -o default",
			},
		},
		{
			arg: "zsh",
			contains: []string{
				"#compdef mako",
				"_mako()",
				"words[2,CURRENT-1]",
				"__complete",
				"_describe",
				"_files -/",
				"compdef _mako mako",
			},
		},
		{
			arg: "fish",
			contains: []string{
				"function __mako_complete",
				"commandline -opc",
				"commandline -ct",
				"__complete",
				"__fish_complete_path",
				"__fish_complete_directories",
				"complete -c mako -f -a '(__mako_complete)'",
			},
		},
		{
			arg: "powershell",
			contains: []string{
				"Register-ArgumentCompleter -Native -CommandName mako",
				"$cursorPosition",
				"-cur=$wordToComplete",
				"'__complete'",
				"CompletionResult",
				"#files",
				"#dirs",
			},
		},
		{
			arg: "pwsh",
			contains: []string{
				"Register-ArgumentCompleter -Native -CommandName mako",
				"-cur=$wordToComplete",
			},
		},
		{
			arg: "ps",
			contains: []string{
				"Register-ArgumentCompleter -Native -CommandName mako",
			},
		},
		{
			arg: "nushell",
			contains: []string{
				`def "nu-complete mako"`,
				`^mako __complete`,
				`export extern mako [`,
				`...args: string@"nu-complete mako"`,
			},
			forbids: []string{
				`export extern "mako whoami"`,
				`export extern "mako run"`,
				`--worktree`,
			},
		},
		{
			arg: "nu",
			contains: []string{
				`def "nu-complete mako"`,
				`export extern mako [`,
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
			for _, bad := range tc.forbids {
				if strings.Contains(got, bad) {
					t.Errorf("completion(%q) must not contain %q", tc.arg, bad)
				}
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

// TestCompletionCatalogMatchesMainDispatch verifies every public command
// handled in run() inside main.go (excluding internal __complete) matches
// cliCommandCatalog 1:1, and verifies global flags and key FlagSet-backed
// subcommand flags stay in sync with their implementations.
func TestCompletionCatalogMatchesMainDispatch(t *testing.T) {
	hiddenCommands := map[string]bool{
		"__complete": true,
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	var runFn, mainFn *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		switch fn.Name.Name {
		case "run":
			runFn = fn
		case "main":
			mainFn = fn
		}
	}
	if runFn == nil {
		t.Fatal("run() not found in main.go")
	}
	if mainFn == nil {
		t.Fatal("main() not found in main.go")
	}

	dispatched := map[string]bool{}
	ast.Inspect(runFn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.EQL && isArgsZero(node.X) {
				if s, ok := stringLit(node.Y); ok {
					dispatched[s] = true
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

	if !dispatched["__complete"] {
		t.Fatal("expected hidden __complete dispatch in run()")
	}
	for hidden := range hiddenCommands {
		delete(dispatched, hidden)
	}
	if len(dispatched) == 0 {
		t.Fatal("found no public dispatched commands in run()")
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

	// Verify top-level global flags in main() match cliGlobalFlags 1:1.
	mainFlags := extractFlagCalls(mainFn.Body, "flag")
	catalogGlobal := make(map[string]bool, len(cliGlobalFlags))
	for _, f := range cliGlobalFlags {
		catalogGlobal[f.Name] = true
		if !mainFlags[f.Name] {
			t.Errorf("global flag %q is in cliGlobalFlags but not registered in main()", f.Name)
		}
	}
	for name := range mainFlags {
		if !catalogGlobal[name] {
			t.Errorf("global flag %q is registered in main() but missing from cliGlobalFlags", name)
		}
	}

	// Verify FlagSet-backed subcommands match catalog flags 1:1.
	flagSetChecks := []struct {
		file    string
		fn      string
		cmdPath []string
	}{
		{file: "main.go", fn: "parseAllowArgs", cmdPath: []string{"allow"}},
		{file: "json_lists.go", fn: "listNodesCmd", cmdPath: []string{"nodes"}},
		{file: "json_lists.go", fn: "listSessionsCmd", cmdPath: []string{"ls"}},
		{file: "json_lists.go", fn: "listAgentsCmd", cmdPath: []string{"agents"}},
		{file: "daemon.go", fn: "daemonStatusCmd", cmdPath: []string{"daemon", "status"}},
		{file: "layout.go", fn: "layoutShowCmd", cmdPath: []string{"layout", "show"}},
		{file: "layout.go", fn: "layoutSplitCmd", cmdPath: []string{"layout", "split"}},
		{file: "layout.go", fn: "layoutFocusCmd", cmdPath: []string{"layout", "focus"}},
		{file: "layout.go", fn: "layoutZoomCmd", cmdPath: []string{"layout", "zoom"}},
		{file: "layout.go", fn: "layoutMoveCmd", cmdPath: []string{"layout", "move"}},
		{file: "layout.go", fn: "layoutSwapCmd", cmdPath: []string{"layout", "swap"}},
		{file: "layout.go", fn: "layoutResizeCmd", cmdPath: []string{"layout", "resize"}},
		{file: "events.go", fn: "eventsCmd", cmdPath: []string{"events"}},
		{file: "terminal.go", fn: "buildSendRequest", cmdPath: []string{"send"}},
		{file: "terminal.go", fn: "sendKeyCmd", cmdPath: []string{"send-key"}},
		{file: "terminal.go", fn: "captureCmd", cmdPath: []string{"capture"}},
		{file: "terminal.go", fn: "waitCmd", cmdPath: []string{"wait"}},
		{file: "open.go", fn: "parseOpenArgs", cmdPath: []string{"open"}},
		{file: "cp.go", fn: "runCp", cmdPath: []string{"cp"}},
		{file: "forward.go", fn: "parseForwardMainArgs", cmdPath: []string{"forward"}},
		{file: "forward.go", fn: "parseForwardSSHAgentArgs", cmdPath: []string{"forward", "ssh-agent"}},
		{file: "whoami.go", fn: "whoamiCmd", cmdPath: []string{"whoami"}},
		{file: "doctor.go", fn: "doctorCmd", cmdPath: []string{"doctor"}},
		{file: "keymap.go", fn: "keymapInspectCmd", cmdPath: []string{"keymap"}},
		{file: "keymap.go", fn: "keymapInspectCmd", cmdPath: []string{"keymap", "inspect"}},
		{file: "keymap.go", fn: "keymapConflictsCmd", cmdPath: []string{"keymap", "conflicts"}},
		{file: "keymap.go", fn: "keymapModesCmd", cmdPath: []string{"keymap", "modes"}},
		{file: "routines.go", fn: "routineSpec", cmdPath: []string{"routines", "add"}},
		{file: "ssh.go", fn: "sshAdd", cmdPath: []string{"ssh", "add"}},
		{file: "ssh.go", fn: "sshInstall", cmdPath: []string{"ssh", "install"}},
		{file: "terminfo.go", fn: "terminfoStatusCmd", cmdPath: []string{"terminfo", "status"}},
		{file: "terminfo.go", fn: "terminfoSetupCmd", cmdPath: []string{"terminfo", "setup"}},
		{file: "terminfo.go", fn: "terminfoRemoveCmd", cmdPath: []string{"terminfo", "remove"}},
		{file: "terminfo.go", fn: "terminfoHostInstallCmd", cmdPath: []string{"terminfo", "host", "install"}},
		{file: "terminfo.go", fn: "terminfoHostListCmd", cmdPath: []string{"terminfo", "host", "list"}},
		{file: "terminfo.go", fn: "terminfoHostRemoveCmd", cmdPath: []string{"terminfo", "host", "remove"}},
		{file: "projects.go", fn: "listProjectsCmd", cmdPath: []string{"projects", "list"}},
		{file: "projects.go", fn: "addProjectCmd", cmdPath: []string{"projects", "add"}},
		{file: "meta.go", fn: "metaListCmd", cmdPath: []string{"meta", "list"}},
		{file: "meta.go", fn: "metaShowCmd", cmdPath: []string{"meta", "show"}},
		{file: "meta.go", fn: "metaCheckCmd", cmdPath: []string{"meta", "check"}},
		{file: "meta.go", fn: "metaRunCmd", cmdPath: []string{"meta", "run"}},
		{file: "meta.go", fn: "metaMigrateCmd", cmdPath: []string{"meta", "migrate"}},
		{file: "plugins.go", fn: "migratePluginsCmd", cmdPath: []string{"plugins", "migrate"}},
		{file: "publish.go", fn: "indexPackage", cmdPath: []string{"plugins", "index"}},
		{file: "acp.go", fn: "acpPresetsCmd", cmdPath: []string{"acp", "presets"}},
		{file: "acp.go", fn: "acpSessionsCmd", cmdPath: []string{"acp", "sessions"}},
		{file: "acp.go", fn: "acpImportCmd", cmdPath: []string{"acp", "import"}},
		{file: "acp.go", fn: "acpInstallCmd", cmdPath: []string{"acp", "install"}},
		{file: "daemon.go", fn: "daemonStopCmd", cmdPath: []string{"daemon", "stop"}},
		{file: "daemon.go", fn: "daemonRestartCmd", cmdPath: []string{"daemon", "restart"}},
		{file: "daemon.go", fn: "daemonLogsCmd", cmdPath: []string{"daemon", "logs"}},
		{file: "daemon.go", fn: "daemonInstallCmd", cmdPath: []string{"daemon", "install"}},
		{file: "daemon.go", fn: "daemonUninstallCmd", cmdPath: []string{"daemon", "uninstall"}},
		{file: "skill.go", fn: "skillStatusCmd", cmdPath: []string{"skill", "status"}},
		{file: "skill.go", fn: "skillSetupCmd", cmdPath: []string{"skill", "setup"}},
		{file: "skill.go", fn: "skillRemoveCmd", cmdPath: []string{"skill", "remove"}},
		{file: "api.go", fn: "apiListCmd", cmdPath: []string{"api", "list"}},
		{file: "api.go", fn: "apiDescribeCmd", cmdPath: []string{"api", "describe"}},
		{file: "api.go", fn: "apiCallCmd", cmdPath: []string{"api", "call"}},
		{file: "client_actions.go", fn: "clientListCmd", cmdPath: []string{"client", "list"}},
		{file: "client_actions.go", fn: "clientActionCmd", cmdPath: []string{"client", "action"}},
		{file: "actions.go", fn: "actionListCmd", cmdPath: []string{"action", "list"}},
		{file: "actions.go", fn: "actionRunCmd", cmdPath: []string{"action", "run"}},
		{file: "config_check.go", fn: "configCheckCmd", cmdPath: []string{"config", "check"}},
	}
	for _, chk := range flagSetChecks {
		parsed, err := parser.ParseFile(fset, chk.file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", chk.file, err)
		}
		var target *ast.FuncDecl
		for _, d := range parsed.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == chk.fn {
				target = fn
				break
			}
		}
		if target == nil {
			t.Fatalf("%s not found in %s", chk.fn, chk.file)
		}
		spec := lookupCatalogPath(chk.cmdPath)
		if spec == nil {
			t.Fatalf("catalog path %v not found", chk.cmdPath)
		}
		implFlags := extractFlagCalls(target.Body, "fs")
		catFlags := make(map[string]bool, len(spec.Flags))
		for _, f := range spec.Flags {
			catFlags[f.Name] = true
			if !implFlags[f.Name] {
				t.Errorf("%v: catalog flag %q not registered in %s:%s", chk.cmdPath, f.Name, chk.file, chk.fn)
			}
		}
		for name := range implFlags {
			if !catFlags[name] {
				t.Errorf("%v: flag %q registered in %s:%s but missing from catalog", chk.cmdPath, name, chk.file, chk.fn)
			}
		}
	}

	// Verify publishOps and storeOps are all represented under plugins subcommands.
	pluginsSpec := lookupCatalogPath([]string{"plugins"})
	if pluginsSpec == nil {
		t.Fatal("plugins not found in cliCommandCatalog")
	}
	for op := range publishOps {
		if findCommand(pluginsSpec.Subcommands, op) == nil {
			t.Errorf("publish op %q missing from plugins catalog subcommands", op)
		}
	}
	for op := range storeOps {
		if findCommand(pluginsSpec.Subcommands, op) == nil {
			t.Errorf("store op %q missing from plugins catalog subcommands", op)
		}
	}
}

func lookupCatalogPath(path []string) *cliCommandSpec {
	cmds := cliCommandCatalog
	var cur *cliCommandSpec
	for _, name := range path {
		cur = findCommand(cmds, name)
		if cur == nil {
			return nil
		}
		cmds = cur.Subcommands
	}
	return cur
}

func extractFlagCalls(body *ast.BlockStmt, receiver string) map[string]bool {
	found := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != receiver {
			return true
		}
		switch sel.Sel.Name {
		case "Bool", "String", "Int", "Int64", "Uint", "Uint64", "Float64", "Duration":
			if s, ok := stringLit(call.Args[0]); ok {
				found[s] = true
			}
		case "Var", "BoolVar", "StringVar", "IntVar", "Int64Var", "UintVar", "Uint64Var", "Float64Var", "DurationVar":
			if len(call.Args) >= 2 {
				if s, ok := stringLit(call.Args[1]); ok {
					found[s] = true
				}
			}
		}
		return true
	})
	return found
}

func itemValues(res completionResult) []string {
	out := make([]string, len(res.Items))
	for i, it := range res.Items {
		out[i] = it.Value
	}
	return out
}

func TestCompleteEngine(t *testing.T) {
	tests := []struct {
		name           string
		prev           []string
		cur            string
		wantDirective  completionDirective
		wantExact      []string // if non-nil, exact sorted list of Values
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:          "root empty suggests commands",
			prev:          nil,
			cur:           "",
			wantDirective: directiveNone,
			wantContains:  []string{"ls", "run", "open", "cp", "whoami", "keymap", "completion", "meta", "plugins", "projects"},
		},
		{
			name:          "keymap subcommands",
			prev:          []string{"keymap"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"conflicts", "inspect", "list", "modes"},
		},
		{
			name:          "keymap top-level flags",
			prev:          []string{"keymap"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--check", "--config", "--conflicts", "--json", "--mode", "--platform"},
		},
		{
			name:          "keymap --platform choices",
			prev:          []string{"keymap", "--platform"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"darwin", "linux", "windows"},
		},
		{
			name:          "keymap conflicts flags",
			prev:          []string{"keymap", "conflicts"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--config", "--json", "--mode", "--platform"},
		},
		{
			name:          "open flags",
			prev:          []string{"open"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--allow-unsafe", "--env", "--json", "--listen", "--no-tunnel", "--node", "--session", "--shell", "--tunnel-timeout", "--wait"},
		},
		{
			name:          "open shell choices",
			prev:          []string{"open", "--env", "--shell"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"fish", "pwsh", "sh"},
		},
		{
			name:          "cp flags",
			prev:          []string{"cp"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"--json", "-R", "-p", "-r"},
		},
		{
			name:          "meta subcommands",
			prev:          []string{"meta"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"check", "list", "migrate", "run", "show"},
		},
		{
			name:          "terminfo subcommands",
			prev:          []string{"terminfo"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"host", "remove", "setup", "status"},
		},
		{
			name:          "terminfo setup flags",
			prev:          []string{"terminfo", "setup"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--dry-run", "--json", "--ssh-config", "--terminfo-dir"},
		},
		{
			name:          "terminfo setup --terminfo-dir suggests dirs",
			prev:          []string{"terminfo", "setup", "--terminfo-dir"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "terminfo host subcommands",
			prev:          []string{"terminfo", "host"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"install", "list", "remove"},
		},
		{
			name:          "terminfo host install interleaved flags",
			prev:          []string{"terminfo", "host", "install", "prod"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--identity", "--json", "--port", "--ssh-config"},
		},
		{
			name:          "terminfo host install --identity suggests files",
			prev:          []string{"terminfo", "host", "install", "--identity"},
			cur:           "",
			wantDirective: directiveFiles,
			wantExact:     []string{},
		},
		{
			name:          "meta run flags",
			prev:          []string{"meta", "run", "review"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--dry-run", "--json", "--project", "--session"},
		},
		{
			name:          "meta migrate flags",
			prev:          []string{"meta", "migrate"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--dry-run", "--force", "--json", "--with-agent", "--yes"},
		},
		{
			name:          "meta check file completion",
			prev:          []string{"meta", "check"},
			cur:           "",
			wantDirective: directiveFiles,
		},
		{
			name:          "plugins migrate flags",
			prev:          []string{"plugins", "migrate", "old-clock"},
			cur:           "--",
			wantDirective: directiveNone,
			wantExact:     []string{"--json", "--with-agent"},
		},
		{
			name:           "global -node gpu then space suggests commands",
			prev:           []string{"-node", "gpu"},
			cur:            "",
			wantDirective:  directiveNone,
			wantContains:   []string{"ls", "run", "whoami", "plugins"},
			wantNotContain: []string{"-node", "-device"},
		},
		{
			name:           "global --node gpu then space suggests commands",
			prev:           []string{"--node", "gpu"},
			cur:            "",
			wantDirective:  directiveNone,
			wantContains:   []string{"ls", "run", "whoami"},
			wantNotContain: []string{"--node", "-node"},
		},
		{
			name:           "global -node=gpu then space suggests commands",
			prev:           []string{"-node=gpu"},
			cur:            "",
			wantDirective:  directiveNone,
			wantContains:   []string{"ls", "run", "whoami"},
			wantNotContain: []string{"-node"},
		},
		{
			name:           "used non-repeatable global flag not resuggested",
			prev:           []string{"--node=gpu"},
			cur:            "-",
			wantDirective:  directiveNone,
			wantContains:   []string{"-daemon", "-device", "-project", "-worktree"},
			wantNotContain: []string{"-node", "--node"},
		},
		{
			name:          "repeatable -device remains available after repeated use",
			prev:          []string{"-device", "a", "-device", "b"},
			cur:           "-d",
			wantDirective: directiveNone,
			wantExact:     []string{"-daemon", "-device"},
		},
		{
			name:          "global flag value position never suggests flags or commands",
			prev:          []string{"-node"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "global flag value position with dash cur never suggests flags",
			prev:          []string{"-node"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "global -project value position returns #dirs",
			prev:          []string{"-project"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "global -daemon value position returns #files",
			prev:          []string{"-daemon"},
			cur:           "",
			wantDirective: directiveFiles,
			wantExact:     []string{},
		},
		{
			name:           "goal arg 0 does not suggest set/edit/clear",
			prev:           []string{"goal"},
			cur:            "",
			wantDirective:  directiveNone,
			wantExact:      []string{},
			wantNotContain: []string{"set", "edit", "clear"},
		},
		{
			name:          "goal arg 1 suggests set edit clear",
			prev:          []string{"goal", "s1"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"clear", "edit", "set"},
		},
		{
			name:          "goal arg 1 prefix filter",
			prev:          []string{"goal", "s1"},
			cur:           "s",
			wantDirective: directiveNone,
			wantExact:     []string{"set"},
		},
		{
			name:          "goal arg 2 returns empty",
			prev:          []string{"goal", "s1", "set"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "allow NODE -o suggests -owner",
			prev:          []string{"allow", "NODE"},
			cur:           "-o",
			wantDirective: directiveNone,
			wantExact:     []string{"-owner"},
		},
		{
			name:          "allow NODE --o suggests --owner",
			prev:          []string{"allow", "NODE"},
			cur:           "--o",
			wantDirective: directiveNone,
			wantExact:     []string{"--owner"},
		},
		{
			name:          "allow -owner NODE does not resuggest -owner",
			prev:          []string{"allow", "-owner", "NODE"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "allow NODE -- -o stops flags after --",
			prev:          []string{"allow", "NODE", "--"},
			cur:           "-o",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "projects add suggests #dirs for path arg",
			prev:          []string{"projects", "add"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "projects add interleaved flags after positional",
			prev:          []string{"projects", "add", "/tmp/repo"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"--json", "-dir", "-folder", "-name", "-space"},
		},
		{
			name:          "projects subcommands include ls",
			prev:          []string{"projects"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"add", "dirs", "list", "ls"},
		},
		{
			name:          "projects dirs alias rm resolves to #dirs",
			prev:          []string{"projects", "dirs", "rm"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "projects dirs add variadic #dirs",
			prev:          []string{"projects", "dirs", "add", "/a", "/b"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "plugins pack -key returns #files only",
			prev:          []string{"plugins", "pack", "-key"},
			cur:           "",
			wantDirective: directiveFiles,
			wantExact:     []string{},
		},
		{
			name:          "plugins pack arg 0 returns #dirs",
			prev:          []string{"plugins", "pack"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "plugins subcommands include init",
			prev:          []string{"plugins"},
			cur:           "in",
			wantDirective: directiveNone,
			wantExact:     []string{"index", "init", "inspect", "install"},
		},
		{
			name:          "plugins init arg 1 suggests #dirs",
			prev:          []string{"plugins", "init", "my-plugin"},
			cur:           "",
			wantDirective: directiveDirs,
			wantExact:     []string{},
		},
		{
			name:          "plugins index includes all flags",
			prev:          []string{"plugins", "index"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"-description", "-homepage", "-name", "-registry-name", "-url"},
		},
		{
			name:          "plugins allow-agent arg 0 does not suggest once/always",
			prev:          []string{"plugins", "allow-agent"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "plugins allow-agent arg 1 suggests always/once",
			prev:          []string{"plugins", "allow-agent", "my-plugin"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"always", "once"},
		},
		{
			name:          "plugins --json stops subcommand suggestions",
			prev:          []string{"plugins", "--json"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "routines add includes -disabled",
			prev:          []string{"routines", "add"},
			cur:           "-d",
			wantDirective: directiveNone,
			wantExact:     []string{"-disabled"},
		},
		{
			name:          "routines add -trigger suggests enum values",
			prev:          []string{"routines", "add", "-trigger"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"cron", "forge_ci_failed", "forge_pr_opened"},
		},
		{
			name:          "routines add inline -trigger=forge suggests matching values",
			prev:          []string{"routines", "add"},
			cur:           "-trigger=forge",
			wantDirective: directiveNone,
			wantExact:     []string{"-trigger=forge_ci_failed", "-trigger=forge_pr_opened"},
		},
		{
			name:          "ssh add includes -remote-binary",
			prev:          []string{"ssh", "add"},
			cur:           "-r",
			wantDirective: directiveNone,
			wantExact:     []string{"-remote-binary"},
		},
		{
			name:          "ssh add -mode suggests enum values",
			prev:          []string{"ssh", "add", "-mode"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"auto", "daemon", "direct"},
		},
		{
			name:          "ssh add inline -mode=au suggests -mode=auto",
			prev:          []string{"ssh", "add"},
			cur:           "-mode=au",
			wantDirective: directiveNone,
			wantExact:     []string{"-mode=auto"},
		},
		{
			name:          "ssh add -key returns #files",
			prev:          []string{"ssh", "add", "-key"},
			cur:           "",
			wantDirective: directiveFiles,
			wantExact:     []string{},
		},
		{
			name:          "collision: -node run does not enter run command",
			prev:          []string{"-node", "run"},
			cur:           "",
			wantDirective: directiveNone,
			wantContains:  []string{"ls", "run", "whoami", "plugins"},
		},
		{
			name:           "collision: -node allow does not enter allow command",
			prev:           []string{"-node", "allow"},
			cur:            "-",
			wantDirective:  directiveNone,
			wantContains:   []string{"-daemon", "-device", "-project"},
			wantNotContain: []string{"-owner", "-node"},
		},
		{
			name:           "collision: routines add -name add does not contaminate state",
			prev:           []string{"routines", "add", "-name", "add"},
			cur:            "-",
			wantDirective:  directiveNone,
			wantContains:   []string{"-agent", "-disabled", "-project", "-trigger"},
			wantNotContain: []string{"-name"},
		},
		{
			name:          "global -- terminator stops global flags",
			prev:          []string{"--"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "global -- terminator still completes top-level commands",
			prev:          []string{"--"},
			cur:           "wh",
			wantDirective: directiveNone,
			wantExact:     []string{"whoami"},
		},
		{
			name:          "global -- still allows subcommand flags",
			prev:          []string{"--", "allow", "NODE"},
			cur:           "-o",
			wantDirective: directiveNone,
			wantExact:     []string{"-owner"},
		},
		{
			name:          "run non-interleaved stops flags after agent name",
			prev:          []string{"run", "claude"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "run flags before agent name",
			prev:          []string{"run"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"-auto-name", "-branch", "-setup-sync", "-timeout", "-wait", "-worktree"},
		},
		{
			name:          "skill subcommands",
			prev:          []string{"skill"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"remove", "setup", "status"},
		},
		{
			name:          "skill setup flags",
			prev:          []string{"skill", "setup"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"--all", "--force", "--json", "-agent"},
		},
		{
			name:          "skill setup -agent choices",
			prev:          []string{"skill", "setup", "-agent"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"claude", "codex", "opencode", "pi"},
		},
		{
			name:          "send interleaved flags after session id",
			prev:          []string{"send", "s1"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"-enter", "-raw", "-stdin"},
		},
		{
			name:          "send-key interleaved flags after session id",
			prev:          []string{"send-key", "s1"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"-delay"},
		},
		{
			name:          "capture format value choices",
			prev:          []string{"capture", "-format"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"html", "text", "vt"},
		},
		{
			name:          "wait interleaved flags after session id",
			prev:          []string{"wait", "s1"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"-timeout"},
		},
		{
			name:          "forward suggests ssh-agent subcommand",
			prev:          []string{"forward"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"ssh-agent"},
		},
		{
			name:          "forward flags include repeatable -L and -R",
			prev:          []string{"forward", "-L", "8080:8080"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"--auto", "--json", "--no-reconnect", "--open", "-L", "-R", "-node", "-port", "-session"},
		},
		{
			name:          "forward ssh-agent flags",
			prev:          []string{"forward", "ssh-agent", "s1"},
			cur:           "-",
			wantDirective: directiveNone,
			wantExact:     []string{"--json", "--no-reconnect", "-node"},
		},
		{
			name:          "daemon subcommands include install and uninstall",
			prev:          []string{"daemon"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"install", "logs", "restart", "start", "status", "stop", "uninstall"},
		},
		{
			name:          "daemon stop flag-only command suggests flags on empty cur",
			prev:          []string{"daemon", "stop"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"--if-idle", "--json", "--kill-sessions", "-force"},
		},
		{
			name:          "daemon stop -- stops flag suggestions",
			prev:          []string{"daemon", "stop", "--"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
		{
			name:          "daemon install flag-only command suggests flags on empty cur",
			prev:          []string{"daemon", "install"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"--binary", "--dry-run", "--json", "--max-detached-log-bytes", "--max-sessions", "--ssh", "--windows-mode"},
		},
		{
			name:          "daemon install windows-mode choices",
			prev:          []string{"daemon", "install", "--windows-mode"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"auto", "service", "task"},
		},
		{
			name:          "daemon install binary completes files",
			prev:          []string{"daemon", "install", "--binary"},
			cur:           "",
			wantDirective: directiveFiles,
			wantExact:     []string{},
		},
		{
			name:          "daemon uninstall flag-only command suggests flags on empty cur",
			prev:          []string{"daemon", "uninstall"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"--dry-run", "--json", "--ssh", "--windows-mode"},
		},
		{
			name:          "whoami -j matches -json",
			prev:          []string{"whoami"},
			cur:           "-j",
			wantDirective: directiveNone,
			wantExact:     []string{"-json"},
		},
		{
			name:          "whoami --j matches --json",
			prev:          []string{"whoami"},
			cur:           "--j",
			wantDirective: directiveNone,
			wantExact:     []string{"--json"},
		},
		{
			name:          "completion suggests all shells",
			prev:          []string{"completion"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{"bash", "fish", "nushell", "powershell", "zsh"},
		},
		{
			name:          "unknown top-level command returns empty",
			prev:          []string{"nonexistent"},
			cur:           "",
			wantDirective: directiveNone,
			wantExact:     []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := complete(tc.prev, tc.cur)
			if got.Directive != tc.wantDirective {
				t.Errorf("directive = %q, want %q (items=%v)", got.Directive, tc.wantDirective, itemValues(got))
			}
			vals := itemValues(got)
			if tc.wantExact != nil {
				if !slices.Equal(vals, tc.wantExact) {
					t.Errorf("items = %v, want exact %v", vals, tc.wantExact)
				}
			}
			for _, w := range tc.wantContains {
				if !slices.Contains(vals, w) {
					t.Errorf("items = %v, missing %q", vals, w)
				}
			}
			for _, b := range tc.wantNotContain {
				if slices.Contains(vals, b) {
					t.Errorf("items = %v, unexpectedly contains %q", vals, b)
				}
			}
		})
	}
}

func TestCompleteCmdWireFormatAndZeroIO(t *testing.T) {
	var out bytes.Buffer
	if err := completeCmd([]string{"-cur=s", "--", "goal", "s1"}, &out); err != nil {
		t.Fatalf("completeCmd: %v", err)
	}
	want := "#none\nset\tSet a session goal\n"
	if out.String() != want {
		t.Fatalf("wire output = %q, want %q", out.String(), want)
	}

	// Verify run() dispatches __complete without touching config or daemon socket.
	t.Setenv("HOME", filepath.Join(t.TempDir(), "does-not-exist", "nested"))
	t.Setenv("MAKO_CONFIG_DIR", filepath.Join(t.TempDir(), "missing-cfg"))
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	runErr := run([]string{"__complete", "-cur=-o", "--", "allow", "node1"}, "/nonexistent/mako.sock", false, "", "", false, "", false, false, nil)
	_ = w.Close()
	os.Stdout = origStdout
	var captured bytes.Buffer
	_, _ = captured.ReadFrom(r)
	_ = r.Close()
	if runErr != nil {
		t.Fatalf("run(__complete) failed: %v", runErr)
	}
	if !strings.HasPrefix(captured.String(), "#none\n-owner\t") {
		t.Fatalf("run(__complete) stdout = %q, want #none with -owner candidate", captured.String())
	}
}

func TestParseAllowArgs(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantNode  string
		wantOwner bool
		wantNote  string
		wantErr   bool
	}{
		{
			name:     "node only",
			args:     []string{"node1"},
			wantNode: "node1",
		},
		{
			name:      "node then -owner",
			args:      []string{"node1", "-owner"},
			wantNode:  "node1",
			wantOwner: true,
		},
		{
			name:      "node then --owner",
			args:      []string{"node1", "--owner"},
			wantNode:  "node1",
			wantOwner: true,
		},
		{
			name:      "-owner before node",
			args:      []string{"-owner", "node1"},
			wantNode:  "node1",
			wantOwner: true,
		},
		{
			name:      "--owner before node with note",
			args:      []string{"--owner", "node1", "from", "office"},
			wantNode:  "node1",
			wantOwner: true,
			wantNote:  "from office",
		},
		{
			name:      "node then -owner then note",
			args:      []string{"node1", "-owner", "trusted", "laptop"},
			wantNode:  "node1",
			wantOwner: true,
			wantNote:  "trusted laptop",
		},
		{
			name:      "double dash preserves dash-prefixed note",
			args:      []string{"node1", "--", "-owner", "literal"},
			wantNode:  "node1",
			wantOwner: false,
			wantNote:  "-owner literal",
		},
		{
			name:    "missing node",
			args:    nil,
			wantErr: true,
		},
		{
			name:    "flag only missing node",
			args:    []string{"--owner"},
			wantErr: true,
		},
		{
			name:    "unknown flag rejected",
			args:    []string{"node1", "-unknown"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			node, owner, note, err := parseAllowArgs(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseAllowArgs(%v) succeeded (%q, %v, %q), want error", tc.args, node, owner, note)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseAllowArgs(%v) error: %v", tc.args, err)
			}
			if node != tc.wantNode || owner != tc.wantOwner || note != tc.wantNote {
				t.Errorf("parseAllowArgs(%v) = (%q, %v, %q), want (%q, %v, %q)",
					tc.args, node, owner, note, tc.wantNode, tc.wantOwner, tc.wantNote)
			}
		})
	}
}

func FuzzComplete(f *testing.F) {
	seeds := []string{
		"",
		"-",
		"--",
		"-node\x00gpu\x00",
		"--node\x00run\x00-",
		"-node=gpu\x00",
		"-device\x00a\x00-device\x00b\x00-d",
		"goal\x00s1\x00s",
		"allow\x00NODE\x00--o",
		"allow\x00NODE\x00--\x00-o",
		"routines\x00add\x00-name\x00add\x00-trigger=forge",
		"plugins\x00pack\x00-key\x00",
		"plugins\x00pack\x00-key=path",
		"projects\x00add\x00",
		"ssh\x00add\x00-mode=au",
		"plugins\x00index\x00dir\x00pkg\x00-registry-name",
		"\x00\n\t\r\x1b[31m\x00-\t\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		parts := strings.Split(raw, "\x00")
		var prev []string
		var cur string
		if len(parts) > 0 {
			prev = parts[:len(parts)-1]
			cur = parts[len(parts)-1]
		}

		res := complete(prev, cur)
		switch res.Directive {
		case directiveNone, directiveFiles, directiveDirs, directiveInlineFiles, directiveInlineDirs:
		default:
			t.Fatalf("invalid directive %q for prev=%q cur=%q", res.Directive, prev, cur)
		}

		seen := make(map[string]bool, len(res.Items))
		for i, it := range res.Items {
			if it.Value == "" {
				t.Fatalf("empty candidate value at index %d", i)
			}
			if seen[it.Value] {
				t.Fatalf("duplicate candidate %q", it.Value)
			}
			seen[it.Value] = true
			if i > 0 && res.Items[i-1].Value >= it.Value {
				t.Fatalf("candidates not strictly sorted: %q >= %q", res.Items[i-1].Value, it.Value)
			}
			for _, field := range []string{it.Value, it.Description} {
				for _, r := range field {
					if r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f {
						t.Fatalf("control char %q in field %q", r, field)
					}
				}
			}
		}

		var wire bytes.Buffer
		if err := writeCompletionResult(&wire, res); err != nil {
			t.Fatalf("writeCompletionResult: %v", err)
		}
		lines := strings.Split(strings.TrimSuffix(wire.String(), "\n"), "\n")
		if len(lines) != 1+len(res.Items) {
			t.Fatalf("wire line count = %d, want %d", len(lines), 1+len(res.Items))
		}
		if lines[0] != string(res.Directive) {
			t.Fatalf("wire directive line = %q, want %q", lines[0], res.Directive)
		}
		for i, line := range lines[1:] {
			if strings.Count(line, "\t") != 1 {
				t.Fatalf("wire line %d has %d tabs: %q", i+1, strings.Count(line, "\t"), line)
			}
		}
	})
}

func TestCompletionScriptSyntax(t *testing.T) {
	shells := []struct {
		name string
		bin  string
		args []string
	}{
		{name: "bash", bin: "bash", args: []string{"-n"}},
		{name: "bash32", bin: "/bin/bash", args: []string{"-n"}},
		{name: "zsh", bin: "zsh", args: []string{"-n"}},
		{name: "fish", bin: "fish", args: []string{"-n"}},
	}

	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			bin, err := exec.LookPath(sh.bin)
			if err != nil {
				t.Skipf("%s not installed", sh.bin)
			}
			shellArg := sh.name
			if shellArg == "bash32" {
				shellArg = "bash"
			}
			script, err := renderCompletion(shellArg)
			if err != nil {
				t.Fatalf("renderCompletion(%q): %v", shellArg, err)
			}
			cmd := exec.Command(bin, sh.args...)
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s %v failed: %v\n%s", bin, sh.args, err, out)
			}
		})
	}
}

func TestCompletionE2EBashAndZsh(t *testing.T) {
	binDir := t.TempDir()
	makoBin := filepath.Join(binDir, "mako")
	build := exec.Command("go", "build", "-o", makoBin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build test mako binary: %v\n%s", err, out)
	}

	workDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(workDir, "alpha-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "beta-file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(workDir, "key=part:dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	bashScript, err := renderCompletion("bash")
	if err != nil {
		t.Fatal(err)
	}
	zshScript, err := renderCompletion("zsh")
	if err != nil {
		t.Fatal(err)
	}

	bashBins := []string{}
	for _, candidate := range []string{"/bin/bash", "bash"} {
		if p, err := exec.LookPath(candidate); err == nil && !slices.Contains(bashBins, p) {
			bashBins = append(bashBins, p)
		}
	}

	for _, bashBin := range bashBins {
		t.Run("bash:"+filepath.Base(bashBin)+":"+bashBin, func(t *testing.T) {
			harness := bashScript + `
run_case() {
  local label="$1"
  shift
  local cword="$1"
  shift
  COMP_WORDS=("$@")
  COMP_CWORD="$cword"
  COMPREPLY=()
  _mako_completions
  printf '%s:' "$label"
  local first=1 r
  if (( ${#COMPREPLY[@]} > 0 )); then
    for r in "${COMPREPLY[@]}"; do
      if (( first )); then
        printf '%s' "$r"
        first=0
      else
        printf ',%s' "$r"
      fi
    done
  fi
  printf '\n'
}

run_case "global_node" 3 mako -node gpu ""
run_case "global_node_eq" 4 mako -node = gpu ""
run_case "global_node_val" 2 mako -node ""
run_case "goal_arg0" 2 mako goal ""
run_case "goal_arg1" 3 mako goal s1 ""
run_case "allow_owner" 3 mako allow NODE -o
run_case "ssh_mode_eq" 5 mako ssh add -mode = au
run_case "mode_split_empty" 4 mako ssh add -mode =
run_case "mode_unsplit" 3 mako ssh add -mode=au
run_case "mode_unsplit_empty" 3 mako ssh add -mode=
run_case "inline_file" 5 mako plugins pack -key = "$PWD/beta"
run_case "inline_nested_breaks" 3 mako plugins pack -key=key=part:d
run_case "dir_nested_breaks" 7 mako projects add key = part : d

COMP_WORDBREAKS="${COMP_WORDBREAKS//:}"
run_case "inline_eq_only" 3 mako plugins pack -key=key=part:d
COMP_WORDBREAKS="${COMP_WORDBREAKS//=}"
run_case "mode_no_breaks" 3 mako ssh add -mode=au
run_case "inline_no_breaks" 3 mako plugins pack -key=key=part:d
COMP_WORDBREAKS+=":"
run_case "dir_colon_only" 3 mako projects add key=part:d
run_case "projects_add_dirs" 3 mako projects add ""
run_case "pack_key_files" 4 mako plugins pack -key ""
`
			cmd := exec.Command(bashBin, "-u")
			cmd.Dir = workDir
			cmd.Env = append(cmd.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s e2e failed: %v\n%s", bashBin, err, out)
			}
			got := parseE2EOutput(t, string(out))
			assertE2EContains(t, got["global_node"], "ls", "whoami", "completion", "plugins")
			assertE2EContains(t, got["global_node_eq"], "ls", "whoami", "completion", "plugins")
			assertE2EEqual(t, "global_node_val", got["global_node_val"], nil)
			assertE2EEqual(t, "goal_arg0", got["goal_arg0"], nil)
			assertE2EEqual(t, "goal_arg1", got["goal_arg1"], []string{"clear", "edit", "set"})
			assertE2EEqual(t, "allow_owner", got["allow_owner"], []string{"-owner"})
			assertE2EEqual(t, "ssh_mode_eq", got["ssh_mode_eq"], []string{"auto"})
			modes := []string{"auto", "daemon", "direct"}
			assertE2EEqual(t, "mode_split_empty", got["mode_split_empty"], modes)
			assertE2EEqual(t, "mode_unsplit", got["mode_unsplit"], []string{"auto"})
			assertE2EEqual(t, "mode_unsplit_empty", got["mode_unsplit_empty"], modes)
			assertE2EEqual(t, "inline_file", got["inline_file"], []string{filepath.Join(workDir, "beta-file.txt")})
			assertE2EEqual(t, "inline_nested_breaks", got["inline_nested_breaks"], []string{"dir"})
			assertE2EEqual(t, "dir_nested_breaks", got["dir_nested_breaks"], []string{"dir"})
			assertE2EEqual(t, "inline_eq_only", got["inline_eq_only"], []string{"part:dir"})
			assertE2EEqual(t, "mode_no_breaks", got["mode_no_breaks"], []string{"-mode=auto"})
			assertE2EEqual(t, "inline_no_breaks", got["inline_no_breaks"], []string{"-key=key=part:dir"})
			assertE2EEqual(t, "dir_colon_only", got["dir_colon_only"], []string{"dir"})
			assertE2EContains(t, got["projects_add_dirs"], "alpha-dir")
			assertE2ENotContains(t, got["projects_add_dirs"], "beta-file.txt")
			assertE2EContains(t, got["pack_key_files"], "alpha-dir", "beta-file.txt")
		})
	}

	if zshBin, err := exec.LookPath("zsh"); err == nil {
		t.Run("zsh", func(t *testing.T) {
			harness := zshScript + `
_describe() {
  local arr_name="${@[-1]}"
  local -a items
  items=("${(@P)arr_name}")
  local item val
  for item in "${items[@]}"; do
    val="${item%%:*}"
    RESULTS+=("cand:${val}")
  done
}
_files() {
  if [[ "${1:-}" == "-/" ]]; then
    RESULTS+=("dir_files")
  else
    RESULTS+=("all_files")
  fi
}
run_case() {
  local label="$1"
  shift
  local cur_idx="$1"
  shift
  words=("$@")
  CURRENT="$cur_idx"
  RESULTS=()
  _mako
  printf '%s:%s\n' "$label" "${(j:,:)RESULTS}"
}

run_case "global_node" 4 mako -node gpu ""
run_case "global_node_val" 3 mako -node ""
run_case "goal_arg0" 3 mako goal ""
run_case "goal_arg1" 4 mako goal s1 ""
run_case "allow_owner" 4 mako allow NODE -o
run_case "ssh_mode_eq" 4 mako ssh add -mode=au
run_case "projects_add_dirs" 4 mako projects add ""
run_case "pack_key_files" 5 mako plugins pack -key ""
`
			cmd := exec.Command(zshBin, "-f")
			cmd.Dir = workDir
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("zsh e2e failed: %v\n%s", err, out)
			}
			got := parseE2EOutput(t, string(out))
			assertE2EContains(t, got["global_node"], "cand:ls", "cand:whoami", "cand:completion", "cand:plugins")
			assertE2EEqual(t, "global_node_val", got["global_node_val"], nil)
			assertE2EEqual(t, "goal_arg0", got["goal_arg0"], nil)
			assertE2EEqual(t, "goal_arg1", got["goal_arg1"], []string{"cand:clear", "cand:edit", "cand:set"})
			assertE2EEqual(t, "allow_owner", got["allow_owner"], []string{"cand:-owner"})
			assertE2EEqual(t, "ssh_mode_eq", got["ssh_mode_eq"], []string{"cand:-mode=auto"})
			assertE2EEqual(t, "projects_add_dirs", got["projects_add_dirs"], []string{"dir_files"})
			assertE2EEqual(t, "pack_key_files", got["pack_key_files"], []string{"all_files"})
		})
	}
}

func parseE2EOutput(t *testing.T, out string) map[string][]string {
	t.Helper()
	res := map[string][]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("unexpected e2e output line %q", line)
		}
		if v == "" {
			res[k] = nil
		} else {
			res[k] = strings.Split(v, ",")
		}
	}
	return res
}

func assertE2EEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

func assertE2EContains(t *testing.T, got []string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !slices.Contains(got, w) {
			t.Errorf("got %v, missing %q", got, w)
		}
	}
}

func assertE2ENotContains(t *testing.T, got []string, bads ...string) {
	t.Helper()
	for _, b := range bads {
		if slices.Contains(got, b) {
			t.Errorf("got %v, unexpectedly contains %q", got, b)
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
