package metaprompt_test

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/registry"
)

// Built-in meta prompts (//meta, //plugin) are offered to the agents
// that get the mako MCP server, and to no other.
func TestBuiltinsAreForAgentsWithMCP(t *testing.T) {
	t.Parallel()
	var want []string
	for _, d := range registry.All() {
		// An unwatched agent leaves the servers out: they can't reach it.
		_, unwatched := d.(agent.Unwatched)
		if _, ok := d.(agent.Servers); ok && !unwatched {
			want = append(want, d.Info().Name)
		}
	}
	slices.Sort(want)
	for _, name := range []string{metaprompt.MetaName, metaprompt.PluginName} {
		b := metaprompt.BuiltinMetaPrompt(name)
		if b == nil {
			t.Fatalf("built-in //%s not found", name)
		}
		got := slices.Clone(b.Agents)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("//%s is for %v; the agents with MCP servers are %v", name, got, want)
		}
	}
}
