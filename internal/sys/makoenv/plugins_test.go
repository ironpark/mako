package makoenv_test

import (
	"testing"

	"github.com/ironpark/mako/internal/sys/makoenv"
)

func TestParsePluginAllowFilter(t *testing.T) {
	t.Parallel()

	// Unset -> allow all.
	allowAll := makoenv.ParsePluginAllowFilter("", false)
	if !allowAll("echo", "combine") || !allowAll("other", "tool") {
		t.Fatal("unset filter should allow all plugins and tools")
	}

	// Explicitly empty, whitespace, "none", "-", or empty commas -> deny all.
	for _, spec := range []string{"", "   ", "\t\n", "none", "NONE", "None", "-", " - ", ",,,", " , "} {
		allow := makoenv.ParsePluginAllowFilter(spec, true)
		if allow("echo", "combine") || allow("other", "op") {
			t.Errorf("ParsePluginAllowFilter(%q, true) allowed a tool, want deny-all", spec)
		}
	}

	// Specific plugins and plugin:tool entries.
	allow := makoenv.ParsePluginAllowFilter(" alpha , beta:run , , gamma:inspect ", true)
	cases := []struct {
		plugin string
		tool   string
		want   bool
	}{
		{"alpha", "anything", true},
		{"alpha", "other", true},
		{"beta", "run", true},
		{"beta", "delete", false},
		{"gamma", "inspect", true},
		{"gamma", "write", false},
		{"delta", "run", false},
	}
	for _, tc := range cases {
		if got := allow(tc.plugin, tc.tool); got != tc.want {
			t.Errorf("allow(%q, %q) = %v, want %v", tc.plugin, tc.tool, got, tc.want)
		}
	}
}

func TestLookupPluginAllowFilterPrecedence(t *testing.T) {
	t.Parallel()

	lookupMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	// Neither set -> allow all, set == false.
	allow, set := makoenv.LookupPluginAllowFilter(lookupMap(nil))
	if set {
		t.Fatal("expected set=false when neither env var is present")
	}
	if !allow("any", "tool") {
		t.Fatal("expected allow-all when unset")
	}

	// AGENT_MAKO_PLUGINS="" overrides MAKO_PLUGINS="echo" -> deny all!
	allow, set = makoenv.LookupPluginAllowFilter(lookupMap(map[string]string{
		"AGENT_MAKO_PLUGINS": "",
		"MAKO_PLUGINS":       "echo",
	}))
	if !set {
		t.Fatal("expected set=true when AGENT_MAKO_PLUGINS is explicitly empty")
	}
	if allow("echo", "combine") {
		t.Fatal("explicit empty AGENT_MAKO_PLUGINS must deny all even if MAKO_PLUGINS is set")
	}

	// Fallback to MAKO_PLUGINS when AGENT_MAKO_PLUGINS is unset.
	allow, set = makoenv.LookupPluginAllowFilter(lookupMap(map[string]string{
		"MAKO_PLUGINS": "echo:combine",
	}))
	if !set {
		t.Fatal("expected set=true when MAKO_PLUGINS is set")
	}
	if !allow("echo", "combine") || allow("echo", "secret") {
		t.Fatal("MAKO_PLUGINS fallback filter did not enforce echo:combine")
	}
}

func FuzzParsePluginAllowFilter(f *testing.F) {
	f.Add("", false)
	f.Add("", true)
	f.Add("none", true)
	f.Add("-", true)
	f.Add("echo,other:tool", true)
	f.Add(",,,", true)
	f.Fuzz(func(t *testing.T, raw string, set bool) {
		allow := makoenv.ParsePluginAllowFilter(raw, set)
		if allow == nil {
			t.Fatal("ParsePluginAllowFilter returned nil predicate")
		}
		got := allow("echo", "combine")
		if !set && !got {
			t.Fatalf("unset filter denied echo:combine for raw=%q", raw)
		}
		if set && (raw == "" || raw == "none" || raw == "-") && got {
			t.Fatalf("deny-all spec %q allowed echo:combine", raw)
		}
	})
}
