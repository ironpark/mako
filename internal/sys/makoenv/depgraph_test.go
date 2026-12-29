package makoenv_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDependencyBoundaries guards package layer boundaries across the Mako
// workspace so lightweight configuration, client, packaging, and UI targets do
// not regressively pull in heavy runtimes (Wasmtime, QuickJS, SQLite, IVNP
// host/transports, gostty, or concrete agent drivers).
func TestDependencyBoundaries(t *testing.T) {
	t.Parallel()

	rules := []struct {
		target    string
		forbidden []string
	}{
		{
			target: "github.com/ironpark/mako/internal/sys/makoenv",
			forbidden: []string{
				"github.com/ironpark/mako/internal/",
				"github.com/ironpark/mako/pkg/",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/dev/mcp",
			forbidden: []string{
				"github.com/ironpark/mako/internal/",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/agent/agentspec/spec",
			forbidden: []string{
				"github.com/ironpark/mako/internal/",
				"github.com/ironpark/gostty",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/mesh/daemonlock",
			forbidden: []string{
				"github.com/ironpark/mako/internal/wire/config",
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/gostty",
				"github.com/ironpark/mako/internal/agent",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/wire/config",
			forbidden: []string{
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
				"github.com/ironpark/gostty",
				"github.com/ironpark/mako/internal/agent",
				"github.com/ironpark/mako/internal/agent/registry",
				"github.com/ironpark/mako/internal/customactions",
				"github.com/ironpark/mako/internal/dev/zedhost",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/mesh/client",
			forbidden: []string{
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
				"github.com/ironpark/gostty",
				"github.com/ironpark/mako/internal/agent/transcript",
				"github.com/ironpark/mako/internal/agent",
				"github.com/ironpark/mako/internal/agent/registry",
				"github.com/ironpark/mako/internal/customactions",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/plugin/pack",
			forbidden: []string{
				"github.com/ironpark/mako/internal/plugin",
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/plugin/registry",
			forbidden: []string{
				"github.com/ironpark/mako/internal/plugin",
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/plugin",
			forbidden: []string{
				"github.com/ironpark/mako/internal/plugin/apigen",
			},
		},
		{
			target: "github.com/ironpark/mako/cmd/mako",
			forbidden: []string{
				"gosuda.org/ivnp",
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
				"github.com/ironpark/gostty",
				"github.com/ironpark/mako/internal/agent/metaprompt",
				"github.com/ironpark/mako/internal/agent/registry",
				"github.com/ironpark/mako/internal/customactions",
				"github.com/ironpark/mako/internal/dev/mcp/resolver",
				"github.com/ironpark/mako/internal/plugin",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/customactions/spec",
			forbidden: []string{
				"github.com/ironpark/qngg",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/dev/gitops/gitref",
			forbidden: []string{
				"github.com/go-git/go-git/v5",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/agent/metaprompt/spec",
			forbidden: []string{
				"github.com/ironpark/qngg",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/agent/instructions/spec",
			forbidden: []string{
				"github.com/ironpark/qngg",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/app/mobiled",
			forbidden: []string{
				"modernc.org/sqlite",
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"github.com/ironpark/gostty",
				"github.com/ironpark/acp-go",
				"github.com/go-git/go-git/v5",
				"github.com/modelcontextprotocol/go-sdk",
				"github.com/ironpark/mako/internal/plugin",
				"github.com/ironpark/mako/internal/app/daemon",
				"github.com/ironpark/mako/internal/agent/session",
				"github.com/ironpark/mako/internal/agent/registry",
				"github.com/ironpark/mako/internal/agent/metaprompt",
				"github.com/ironpark/mako/internal/customactions",
				"github.com/ironpark/mako/internal/dev/gitops",
				"github.com/ironpark/mako/internal/dev/forge",
				"github.com/ironpark/mako/internal/dev/zedhost",
				"github.com/ironpark/mako/internal/dev/mcp/resolver",
			},
		},
		{
			target: "github.com/ironpark/mako/cmd/mako-gui",
			forbidden: []string{
				"gosuda.org/ivnp",
				"github.com/libp2p/go-libp2p",
				"github.com/quic-go/quic-go",
				"github.com/pion/webrtc/v4",
				"modernc.org/sqlite",
				"github.com/go-git/go-git/v5",
				"github.com/ironpark/qngg",
				"github.com/ironpark/mako/internal/agent/instructions",
				"github.com/ironpark/mako/internal/agent/metaprompt",
				"github.com/ironpark/mako/internal/customactions",
				"github.com/ironpark/mako/internal/dev/gitops",
				"github.com/ironpark/mako/internal/dev/mcp/resolver",
				"github.com/ironpark/mako/internal/dev/zedhost",
				"github.com/ironpark/mako/internal/mesh/p2p",
				"github.com/ironpark/mako/internal/plugin",
				"github.com/ironpark/mako/internal/app/daemon",
			},
		},
	}

	for _, rule := range rules {
		t.Run(rule.target, func(t *testing.T) {
			out, err := exec.Command("go", "list", "-deps", rule.target).CombinedOutput()
			if err != nil {
				t.Fatalf("go list -deps %s: %v\n%s", rule.target, err, out)
			}
			deps := strings.SplitSeq(strings.TrimSpace(string(out)), "\n")
			for dep := range deps {
				if dep == rule.target {
					continue
				}
				for _, bad := range rule.forbidden {
					if strings.HasSuffix(bad, "/") {
						if strings.HasPrefix(dep, bad) {
							t.Errorf("%s transitively imports forbidden prefix %q via %q", rule.target, bad, dep)
						}
					} else if dep == bad {
						t.Errorf("%s transitively imports forbidden package %q", rule.target, dep)
					}
				}
			}
		})
	}
}

// TestSysLayerBoundary guarantees every package under internal/sys/... remains
// a pure L0 foundation package: it may import only stdlib, external/pkg
// libraries, or sibling internal/sys/... packages, never higher internal/ layers.
func TestSysLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/sys/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/sys/...: %v\n%s", err, out)
	}
	const (
		internalPrefix = "github.com/ironpark/mako/internal/"
		sysPrefix      = "github.com/ironpark/mako/internal/sys/"
	)
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			if strings.HasPrefix(dep, internalPrefix) && !strings.HasPrefix(dep, sysPrefix) {
				t.Errorf("%s depends on out-of-layer internal package %q", pkg, dep)
			}
		}
	}
}

// TestWireLayerBoundary guarantees packages under internal/wire/... depend only
// on stdlib, external/pkg libraries, internal/sys/..., sibling internal/wire/...
// packages, or the pure L0 schema packages (agentspec/spec, mcp).
func TestWireLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/wire/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/wire/...: %v\n%s", err, out)
	}
	const (
		internalPrefix = "github.com/ironpark/mako/internal/"
		sysPrefix      = "github.com/ironpark/mako/internal/sys/"
		wirePrefix     = "github.com/ironpark/mako/internal/wire/"
	)
	allowedExternalInternal := map[string]bool{
		"github.com/ironpark/mako/internal/agent/agentspec/spec": true,
		"github.com/ironpark/mako/internal/dev/mcp":              true,
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			if !strings.HasPrefix(dep, internalPrefix) {
				continue
			}
			if strings.HasPrefix(dep, sysPrefix) || strings.HasPrefix(dep, wirePrefix) || allowedExternalInternal[dep] {
				continue
			}
			t.Errorf("%s depends on out-of-layer internal package %q", pkg, dep)
		}
	}
}

// TestMeshLayerBoundary guarantees every package under internal/mesh/...
// depends only on sys/, wire/, mesh/, or the pure L0 schema packages
// (agentspec/spec, mcp).
func TestMeshLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/mesh/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/mesh/...: %v\n%s", err, out)
	}
	const (
		internalPrefix = "github.com/ironpark/mako/internal/"
		sysPrefix      = "github.com/ironpark/mako/internal/sys/"
		wirePrefix     = "github.com/ironpark/mako/internal/wire/"
		meshPrefix     = "github.com/ironpark/mako/internal/mesh/"
	)
	allowedCoreSchema := map[string]bool{
		"github.com/ironpark/mako/internal/agent/agentspec/spec": true,
		"github.com/ironpark/mako/internal/dev/mcp":              true,
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			if !strings.HasPrefix(dep, internalPrefix) {
				continue
			}
			if strings.HasPrefix(dep, sysPrefix) || strings.HasPrefix(dep, wirePrefix) || strings.HasPrefix(dep, meshPrefix) || allowedCoreSchema[dep] {
				continue
			}
			t.Errorf("%s depends on out-of-layer internal package %q", pkg, dep)
		}
	}
}

// TestAgentLayerBoundary guarantees packages under internal/agent/... never
// depend on app composition packages (daemon, gui, ahp), plugins, or P2P host.
func TestAgentLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/agent/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/agent/...: %v\n%s", err, out)
	}
	forbidden := []string{
		"github.com/ironpark/mako/internal/app/",
		"github.com/ironpark/mako/internal/plugin",
		"github.com/ironpark/mako/internal/mesh/p2p",
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			for _, bad := range forbidden {
				if dep == bad || strings.HasPrefix(dep, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(dep, bad)) {
					t.Errorf("%s depends on forbidden package %q", pkg, dep)
				}
			}
		}
	}
}

// TestDevLayerBoundary guarantees packages under internal/dev/... never depend
// on agent/, mesh/, plugin/, or app/ layers.
func TestDevLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/dev/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/dev/...: %v\n%s", err, out)
	}
	forbidden := []string{
		"github.com/ironpark/mako/internal/agent",
		"github.com/ironpark/mako/internal/mesh/",
		"github.com/ironpark/mako/internal/plugin",
		"github.com/ironpark/mako/internal/app/",
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			for _, bad := range forbidden {
				if dep == bad || strings.HasPrefix(dep, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(dep, bad)) {
					t.Errorf("%s depends on forbidden package %q", pkg, dep)
				}
			}
		}
	}
}

// TestPluginLayerBoundary guarantees packages under internal/plugin/... never
// depend on app composition packages (daemon, gui, ahp) or P2P host.
func TestPluginLayerBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", "github.com/ironpark/mako/internal/plugin/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/plugin/...: %v\n%s", err, out)
	}
	forbidden := []string{
		"github.com/ironpark/mako/internal/app/",
		"github.com/ironpark/mako/internal/mesh/p2p",
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pkg, depsStr, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		for dep := range strings.FieldsSeq(depsStr) {
			for _, bad := range forbidden {
				if dep == bad || strings.HasPrefix(dep, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(dep, bad)) {
					t.Errorf("%s depends on forbidden package %q", pkg, dep)
				}
			}
		}
	}
}

// TestAppIsolationBoundary guarantees the top-level app packages under
// internal/app/{daemon,gui,ahp} never import one another (daemon may validate
// AHP listen addresses via the stdlib-only ahp/listenaddr helper).
func TestAppIsolationBoundary(t *testing.T) {
	t.Parallel()

	cases := []struct {
		target    string
		forbidden []string
	}{
		{
			target: "github.com/ironpark/mako/internal/app/daemon/...",
			forbidden: []string{
				"github.com/ironpark/mako/internal/app/gui",
				"github.com/ironpark/mako/internal/app/ahp",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/app/gui/...",
			forbidden: []string{
				"github.com/ironpark/mako/internal/app/daemon",
				"github.com/ironpark/mako/internal/app/ahp",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/app/ahp/...",
			forbidden: []string{
				"github.com/ironpark/mako/internal/app/daemon",
				"github.com/ironpark/mako/internal/app/gui",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			out, err := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{range .Deps}}{{.}} {{end}}", tc.target).CombinedOutput()
			if err != nil {
				t.Fatalf("go list %s: %v\n%s", tc.target, err, out)
			}
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				pkg, depsStr, ok := strings.Cut(line, "|")
				if !ok {
					continue
				}
				for dep := range strings.FieldsSeq(depsStr) {
					for _, bad := range tc.forbidden {
						if dep == bad || (strings.HasPrefix(dep, bad+"/") && dep != "github.com/ironpark/mako/internal/app/ahp/listenaddr") {
							t.Errorf("%s depends on sibling app package %q", pkg, dep)
						}
					}
				}
			}
		})
	}
}

// TestDaemonDirectDriverImports guards internal/app/daemon against directly
// importing concrete drivers (agy, claude, codex, opencode, pi) whose
// capabilities belong on internal/agent interfaces looked up via registry or
// isolated protocol helper subpackages (such as codex/appserver). Checked across
// darwin, linux, and windows build tags.
func TestDaemonDirectDriverImports(t *testing.T) {
	t.Parallel()

	forbidden := map[string]bool{
		"github.com/ironpark/mako/internal/agent/agy":      true,
		"github.com/ironpark/mako/internal/agent/claude":   true,
		"github.com/ironpark/mako/internal/agent/codex":    true,
		"github.com/ironpark/mako/internal/agent/opencode": true,
		"github.com/ironpark/mako/internal/agent/pi":       true,
	}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "github.com/ironpark/mako/internal/app/daemon/...")
			cmd.Env = append(os.Environ(), "GOOS="+goos)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("GOOS=%s go list internal/app/daemon/...: %v\n%s", goos, err, out)
			}
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 2 {
					continue
				}
				pkg := fields[0]
				for _, imp := range fields[1:] {
					if forbidden[imp] {
						t.Errorf("GOOS=%s: %s directly imports concrete driver %q; use internal/agent capability interfaces via registry or codex/appserver", goos, pkg, imp)
					}
				}
			}
		})
	}
}

// TestRuntimeProviderSwitchAllowlist enforces Invariant I1: runtime session
// control paths and UI action gating in internal/app/daemon and internal/app/gui
// must dispatch by capabilities/protocols rather than comparing provider name
// string literals ("claude", "codex", "agy", "omp"). Only explicitly allowlisted
// launch, configuration, protocol-selection, migration, and preview files may
// match concrete provider names.
func TestRuntimeProviderSwitchAllowlist(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/ironpark/mako").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m: %v\n%s", err, out)
	}
	repoRoot := strings.TrimSpace(string(out))

	// Explicit allowlist of launch/config/migration/protocol-selection files.
	// Runtime dispatch files (handlers.go, host.go, agent_delivery.go, goal.go,
	// side_question.go, rewind.go, gui/chat.go, gui/goal.go, gui/rewind.go)
	// must NEVER appear here.
	allowlist := map[string]bool{
		// Daemon: launch resolution, OMP 3-mode protocol selection, migration,
		// worktree promotion/handoff config, and reattachment.
		"internal/app/daemon/acp_bridge.go":       true,
		"internal/app/daemon/agent_mcp_tools.go":  true,
		"internal/app/daemon/agent_models.go":     true,
		"internal/app/daemon/agents.go":           true,
		"internal/app/daemon/handoff.go":          true,
		"internal/app/daemon/migrate/config.go":   true,
		"internal/app/daemon/migrate/migrate.go":  true,
		"internal/app/daemon/migrate/sessions.go": true,
		"internal/app/daemon/promote.go":          true,
		"internal/app/daemon/reattach.go":         true,
		"internal/app/daemon/saved_sessions.go":   true,
		"internal/app/daemon/ssh_hosts.go":        true,
		// GUI: agent settings/launchers, OMP protocol helpers, team launch, preview.
		"internal/app/gui/agents.go":             true,
		"internal/app/gui/commands.go":           true,
		"internal/app/gui/launchers.go":          true,
		"internal/app/gui/launchmodels.go":       true,
		"internal/app/gui/preview_metaprompt.go": true,
		"internal/app/gui/teams.go":              true,
	}

	providers := map[string]bool{
		"claude": true,
		"codex":  true,
		"agy":    true,
		"omp":    true,
	}
	isProviderLiteral := func(e ast.Expr) (string, bool) {
		lit, ok := e.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(lit.Value)
		if err != nil {
			return "", false
		}
		return v, providers[v]
	}

	fset := token.NewFileSet()
	for _, relRoot := range []string{"internal/app/daemon", "internal/app/gui"} {
		absRoot := filepath.Join(repoRoot, relRoot)
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "i18n" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if allowlist[rel] {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Errorf("parse %s: %v", rel, err)
				return nil
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BinaryExpr:
					if node.Op == token.EQL || node.Op == token.NEQ {
						if p, ok := isProviderLiteral(node.X); ok {
							pos := fset.Position(node.Pos())
							t.Errorf("%s:%d: forbidden provider string comparison (%q); dispatch via capabilities/interfaces instead", rel, pos.Line, p)
						}
						if p, ok := isProviderLiteral(node.Y); ok {
							pos := fset.Position(node.Pos())
							t.Errorf("%s:%d: forbidden provider string comparison (%q); dispatch via capabilities/interfaces instead", rel, pos.Line, p)
						}
					}
				case *ast.CaseClause:
					for _, expr := range node.List {
						if p, ok := isProviderLiteral(expr); ok {
							pos := fset.Position(expr.Pos())
							t.Errorf("%s:%d: forbidden provider string switch case (%q); dispatch via capabilities/interfaces instead", rel, pos.Line, p)
						}
					}
				case *ast.CallExpr:
					sel, ok := node.Fun.(*ast.SelectorExpr)
					if ok && sel.Sel.Name == "EqualFold" && len(node.Args) == 2 {
						for _, arg := range node.Args {
							if p, ok := isProviderLiteral(arg); ok {
								pos := fset.Position(arg.Pos())
								t.Errorf("%s:%d: forbidden provider strings.EqualFold comparison (%q); dispatch via capabilities/interfaces instead", rel, pos.Line, p)
							}
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", relRoot, err)
		}
	}
}

// TestLaunchgateIssuerSealed enforces Invariant I9 statically: the daemon's
// validation gate (internal/app/daemon/checked_launch.go) is the only code
// that may claim launchgate's single Issuer, so no bridge or other package can
// mint a CheckedLaunch. launchgate.NewIssuer also panics on a second claim.
func TestLaunchgateIssuerSealed(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/ironpark/mako").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m: %v\n%s", err, out)
	}
	repoRoot := strings.TrimSpace(string(out))
	const (
		gatePkg  = "github.com/ironpark/mako/internal/app/daemon/launchgate"
		gateDir  = "internal/app/daemon/launchgate/"
		gateFile = "internal/app/daemon/checked_launch.go"
	)

	fset := token.NewFileSet()
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == gateFile || strings.HasPrefix(rel, gateDir) {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		if !importsPkg(file, gatePkg) {
			return nil
		}
		file, err = parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", rel, err)
			return nil
		}
		for _, violation := range checkLaunchgateIssuerSealedAST(fset, rel, file, gatePkg, gateFile) {
			t.Error(violation)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	// Self-test against AST bypass patterns (multi-import shadowing + dot-import).
	t.Run("bypass_patterns_caught", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantHit bool
		}{
			{
				name: "direct_call",
				src: `package p
import "github.com/ironpark/mako/internal/app/daemon/launchgate"
var _ = launchgate.NewIssuer()`,
				wantHit: true,
			},
			{
				name: "multi_import_blank_shadow",
				src: `package p
import lg "github.com/ironpark/mako/internal/app/daemon/launchgate"
import _ "github.com/ironpark/mako/internal/app/daemon/launchgate"
var _ = lg.NewIssuer()`,
				wantHit: true,
			},
			{
				name: "dot_import",
				src: `package p
import . "github.com/ironpark/mako/internal/app/daemon/launchgate"
var _ = NewIssuer()`,
				wantHit: true,
			},
			{
				name: "clean_alias_usage",
				src: `package p
import lg "github.com/ironpark/mako/internal/app/daemon/launchgate"
var _ = lg.OriginExplicit`,
				wantHit: false,
			},
		}
		for _, tc := range cases {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.name+".go", tc.src, 0)
			if err != nil {
				t.Fatalf("%s: parse: %v", tc.name, err)
			}
			hits := checkLaunchgateIssuerSealedAST(fset, tc.name+".go", f, gatePkg, gateFile)
			if (len(hits) > 0) != tc.wantHit {
				t.Errorf("%s: violations=%v, wantHit=%v", tc.name, hits, tc.wantHit)
			}
		}
	})
}

func importsPkg(file *ast.File, target string) bool {
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == target {
			return true
		}
	}
	return false
}

func checkLaunchgateIssuerSealedAST(fset *token.FileSet, rel string, file *ast.File, gatePkg, gateFile string) []string {
	var violations []string
	aliases := map[string]bool{}
	dotImported := false
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p != gatePkg {
			continue
		}
		if imp.Name == nil {
			aliases["launchgate"] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
		case ".":
			dotImported = true
			violations = append(violations, fmt.Sprintf("%s:%d: dot-importing %s is forbidden (Invariant I9)", rel, fset.Position(imp.Pos()).Line, gatePkg))
		default:
			aliases[imp.Name.Name] = true
		}
	}
	if len(aliases) == 0 && !dotImported {
		return violations
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if node.Sel.Name == "NewIssuer" {
				if x, ok := node.X.(*ast.Ident); ok && aliases[x.Name] {
					violations = append(violations, fmt.Sprintf("%s:%d: only %s may call launchgate.NewIssuer (Invariant I9)", rel, fset.Position(node.Pos()).Line, gateFile))
				}
			}
		case *ast.Ident:
			if dotImported && node.Name == "NewIssuer" {
				violations = append(violations, fmt.Sprintf("%s:%d: only %s may call launchgate.NewIssuer (Invariant I9)", rel, fset.Position(node.Pos()).Line, gateFile))
			}
		}
		return true
	})
	return violations
}

// TestCoreMinimalTCB enforces Invariant I8: lightweight core, helper,
// procscope, and wire/agentcli packages must never transitively pull in heavy
// app, plugin, registry, terminal, ACP, git, or P2P dependencies.
func TestCoreMinimalTCB(t *testing.T) {
	t.Parallel()

	targets := []string{
		"github.com/ironpark/mako/internal/wire/agentcli",
		"github.com/ironpark/mako/internal/agent/procscope",
		"github.com/ironpark/mako/internal/agent/helper",
		"github.com/ironpark/mako/internal/wire/corewire",
		"github.com/ironpark/mako/internal/agent/core",
		"github.com/ironpark/mako/cmd/mako-core",
	}
	forbidden := []string{
		"github.com/ironpark/mako/internal/app/",
		"github.com/ironpark/mako/internal/plugin",
		"github.com/ironpark/mako/internal/agent/registry",
		"github.com/ironpark/mako/internal/mesh/p2p",
		"github.com/ironpark/gostty",
		"github.com/ironpark/acp-go",
		"github.com/ironpark/wasmtime-pure-go",
		"modernc.org/sqlite",
		"github.com/go-git/go-git",
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			out, err := exec.Command("go", "list", "-deps", target).CombinedOutput()
			if err != nil {
				t.Fatalf("go list -deps %s: %v\n%s", target, err, out)
			}
			for dep := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				if dep == target {
					continue
				}
				for _, bad := range forbidden {
					if dep == bad || strings.HasPrefix(dep, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(dep, bad)) {
						t.Errorf("%s transitively imports forbidden package %q", target, dep)
					}
				}
			}
		})
	}
}
