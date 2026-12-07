package makoenv

import "strings"

// PluginAllowEnvKeys are the environment variables consulted (in precedence
// order) to restrict which Mako plugins and plugin tools a session may see or
// invoke.
var PluginAllowEnvKeys = [...]string{"AGENT_MAKO_PLUGINS", "MAKO_PLUGINS"}

// LookupPluginAllowSpec resolves AGENT_MAKO_PLUGINS (falling back to
// MAKO_PLUGINS) via lookup.
func LookupPluginAllowSpec(lookup func(string) (string, bool)) (spec string, set bool) {
	if lookup == nil {
		return "", false
	}
	for _, key := range PluginAllowEnvKeys {
		if v, ok := lookup(key); ok {
			return v, true
		}
	}
	return "", false
}

// ParsePluginAllowFilter parses an AGENT_MAKO_PLUGINS / MAKO_PLUGINS spec into
// a plugin/tool allow predicate:
//   - unset (set == false): allow all
//   - explicitly set to "", whitespace, "none", or "-": deny all
//   - comma-separated "pluginID" or "pluginID:toolID" entries: allow listed only
func ParsePluginAllowFilter(raw string, set bool) func(pluginID, toolID string) bool {
	if !set {
		return func(string, string) bool { return true }
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "none") || trimmed == "-" {
		return func(string, string) bool { return false }
	}
	allowedPlugins := map[string]bool{}
	allowedTools := map[string]bool{}
	for entry := range strings.SplitSeq(trimmed, ",") {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if strings.Contains(e, ":") {
			allowedTools[e] = true
		} else {
			allowedPlugins[e] = true
		}
	}
	if len(allowedPlugins) == 0 && len(allowedTools) == 0 {
		return func(string, string) bool { return false }
	}
	return func(pluginID, toolID string) bool {
		return allowedPlugins[pluginID] || allowedTools[pluginID+":"+toolID]
	}
}

// LookupPluginAllowFilter resolves AGENT_MAKO_PLUGINS / MAKO_PLUGINS via
// lookup and returns the parsed allow predicate along with whether either
// variable was explicitly set.
func LookupPluginAllowFilter(lookup func(string) (string, bool)) (func(pluginID, toolID string) bool, bool) {
	spec, set := LookupPluginAllowSpec(lookup)
	return ParsePluginAllowFilter(spec, set), set
}
