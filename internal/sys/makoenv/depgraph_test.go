package makoenv_test

import (
	"os/exec"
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
				"github.com/ironpark/mako/internal/agent/registry",
				"github.com/ironpark/mako/internal/dev/mcp/resolver",
				"github.com/ironpark/mako/internal/plugin",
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
			target: "github.com/ironpark/mako/internal/agent/prompttmpl/spec",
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
				"github.com/ironpark/mako/internal/agent/prompttmpl",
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
				"github.com/ironpark/mako/internal/agent/prompttmpl",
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
// importing lightweight concrete drivers (agy, claude, opencode, pi) whose
// capabilities belong on internal/agent interfaces looked up via registry.
func TestDaemonDirectDriverImports(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{join .Imports \"\\n\"}}", "github.com/ironpark/mako/internal/app/daemon").CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/app/daemon: %v\n%s", err, out)
	}
	forbidden := map[string]bool{
		"github.com/ironpark/mako/internal/agent/agy":      true,
		"github.com/ironpark/mako/internal/agent/claude":   true,
		"github.com/ironpark/mako/internal/agent/opencode": true,
		"github.com/ironpark/mako/internal/agent/pi":       true,
	}
	for imp := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if forbidden[imp] {
			t.Errorf("internal/app/daemon directly imports concrete driver %q; use internal/agent capability interfaces via registry", imp)
		}
	}
}

// TestShimMinimalTCB enforces Invariant I8: lightweight shim, helper,
// procscope, and wire/agentcli packages must never transitively pull in heavy
// app, plugin, registry, terminal, ACP, git, or P2P dependencies.
func TestShimMinimalTCB(t *testing.T) {
	t.Parallel()

	targets := []string{
		"github.com/ironpark/mako/internal/wire/agentcli",
		"github.com/ironpark/mako/internal/agent/procscope",
		"github.com/ironpark/mako/internal/agent/helper",
		"github.com/ironpark/mako/internal/wire/shimwire",
		"github.com/ironpark/mako/internal/agent/shim",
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
