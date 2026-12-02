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
			target: "github.com/ironpark/mako/internal/mcp",
			forbidden: []string{
				"github.com/ironpark/mako/internal/",
				"github.com/ironpark/wasmtime-pure-go",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/agentspec/spec",
			forbidden: []string{
				"github.com/ironpark/mako/internal/",
				"github.com/ironpark/gostty",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/daemonlock",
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
				"github.com/ironpark/mako/internal/zedhost",
			},
		},
		{
			target: "github.com/ironpark/mako/internal/client",
			forbidden: []string{
				"github.com/ironpark/wasmtime-pure-go",
				"github.com/ironpark/qngg",
				"modernc.org/sqlite",
				"github.com/ironpark/gostty",
				"github.com/ironpark/mako/internal/transcript",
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
				"github.com/ironpark/mako/internal/mcp/resolver",
				"github.com/ironpark/mako/internal/plugin",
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
				"github.com/ironpark/mako/internal/p2p",
				"github.com/ironpark/mako/internal/plugin",
				"github.com/ironpark/mako/internal/daemon",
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
		"github.com/ironpark/mako/internal/agentspec/spec": true,
		"github.com/ironpark/mako/internal/mcp":            true,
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
