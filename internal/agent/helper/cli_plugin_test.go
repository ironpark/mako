package helper

import (
	"os"
	"testing"
)

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestPluginEnvFilterExplicitEmptyDeniesAll(t *testing.T) {
	unsetEnv(t, "AGENT_MAKO_PLUGINS")
	unsetEnv(t, "MAKO_PLUGINS")

	// Unset allows everything.
	allow := pluginEnvFilter()
	if !allow("echo", "combine") {
		t.Fatal("unset AGENT_MAKO_PLUGINS should allow all tools")
	}

	// Explicitly empty string denies everything.
	t.Setenv("AGENT_MAKO_PLUGINS", "")
	allow = pluginEnvFilter()
	if allow("echo", "combine") {
		t.Fatal("explicit empty AGENT_MAKO_PLUGINS=\"\" must deny all tools")
	}

	// Specific plugin:tool works.
	t.Setenv("AGENT_MAKO_PLUGINS", "echo:combine")
	allow = pluginEnvFilter()
	if !allow("echo", "combine") || allow("echo", "secret") || allow("other", "combine") {
		t.Fatal("AGENT_MAKO_PLUGINS=echo:combine did not match expected tools")
	}

	// "none" and "-" deny all.
	for _, spec := range []string{"none", "-"} {
		t.Setenv("AGENT_MAKO_PLUGINS", spec)
		if pluginEnvFilter()("echo", "combine") {
			t.Fatalf("AGENT_MAKO_PLUGINS=%q must deny all tools", spec)
		}
	}
}
