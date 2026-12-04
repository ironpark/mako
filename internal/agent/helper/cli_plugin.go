package helper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

func pluginEnvFilter() func(pluginID, toolID string) bool {
	raw, ok := os.LookupEnv("AGENT_MAKO_PLUGINS")
	if !ok {
		raw, ok = os.LookupEnv("MAKO_PLUGINS")
	}
	if !ok {
		return func(string, string) bool { return true }
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return func(string, string) bool { return true }
	}
	if strings.EqualFold(trimmed, "none") || trimmed == "-" {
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
	return func(pluginID, toolID string) bool {
		return allowedPlugins[pluginID] || allowedTools[pluginID+":"+toolID]
	}
}

func filterToolsByEnv(tools []agentcli.ContributedTool, allow func(pluginID, toolID string) bool) []agentcli.ContributedTool {
	var out []agentcli.ContributedTool
	for _, tl := range tools {
		if allow(tl.PluginID, tl.ID) {
			out = append(out, tl)
		}
	}
	return out
}

// RunAgentPlugin implements the `mako-plugin` CLI available in every agent
// session's PATH.
func RunAgentPlugin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	const helpText = `usage:
  mako-plugin list [--json] [plugin-id]
  mako-plugin help <plugin-id> [tool-id]
  mako-plugin call <plugin-id> <tool-id> [--json <json|->] [--<param> <value|-> ...]
`
	if len(args) < 2 {
		fmt.Fprint(stderr, helpText)
		return 2
	}
	socket := args[0]
	sub := args[1]
	rest := args[2:]

	if sub == "-h" || sub == "--help" || (sub == "help" && len(rest) == 0) {
		fmt.Fprint(stdout, helpText)
		return 0
	}

	sessionID, token := agentCLICredentials(socket)
	if sessionID == "" || token == "" {
		fmt.Fprintln(stderr, "mako-plugin: missing AGENT_MAKO_SESSION or session token")
		return 1
	}
	allowEnv := pluginEnvFilter()

	switch sub {
	case "list":
		asJSON := false
		pluginFilter := ""
		for _, a := range rest {
			switch a {
			case "--json", "-json":
				asJSON = true
			default:
				if strings.HasPrefix(a, "-") {
					fmt.Fprintf(stderr, "mako-plugin list: unknown flag %q\n", a)
					return 2
				}
				pluginFilter = a
			}
		}
		resp, err := dialAgentCLI(socket, agentcli.Request{
			Session:  sessionID,
			Token:    token,
			Op:       "plugin_list",
			PluginID: pluginFilter,
		})
		if err != nil {
			fmt.Fprintln(stderr, "mako-plugin:", err)
			return 1
		}
		if !resp.OK {
			fmt.Fprintln(stderr, "mako-plugin:", resp.Error)
			return 1
		}
		visible := filterToolsByEnv(resp.Tools, allowEnv)
		if asJSON {
			if visible == nil {
				visible = []agentcli.ContributedTool{}
			}
			out, _ := json.MarshalIndent(visible, "", "  ")
			_, _ = stdout.Write(append(out, '\n'))
			return 0
		}
		if len(visible) == 0 {
			fmt.Fprintln(stdout, "No plugin tools available.")
			return 0
		}
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PLUGIN\tTOOL\tSCOPE\tDESCRIPTION")
		for _, tl := range visible {
			scope := tl.Scope
			if scope == "" {
				scope = "global"
			}
			desc := strings.TrimPrefix(tl.Description, fmt.Sprintf("[%s plugin] ", tl.PluginID))
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", tl.PluginID, tl.ID, scope, desc)
		}
		_ = w.Flush()
		return 0

	case "help":
		pluginID := rest[0]
		toolFilter := ""
		if len(rest) > 1 {
			toolFilter = rest[1]
		}
		resp, err := dialAgentCLI(socket, agentcli.Request{
			Session:  sessionID,
			Token:    token,
			Op:       "plugin_list",
			PluginID: pluginID,
		})
		if err != nil {
			fmt.Fprintln(stderr, "mako-plugin:", err)
			return 1
		}
		if !resp.OK {
			fmt.Fprintln(stderr, "mako-plugin:", resp.Error)
			return 1
		}
		matched := 0
		for _, tl := range filterToolsByEnv(resp.Tools, allowEnv) {
			if toolFilter != "" && tl.ID != toolFilter {
				continue
			}
			matched++
			scope := tl.Scope
			if scope == "" {
				scope = "global"
			}
			desc := strings.TrimPrefix(tl.Description, fmt.Sprintf("[%s plugin] ", tl.PluginID))
			fmt.Fprintf(stdout, "%s %s (%s)\n  %s\n", tl.PluginID, tl.ID, scope, desc)
			props, _ := tl.Schema["properties"].(map[string]any)
			reqSet := map[string]bool{}
			if reqList, ok := tl.Schema["required"].([]any); ok {
				for _, r := range reqList {
					if s, ok := r.(string); ok {
						reqSet[s] = true
					}
				}
			}
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			sort.Strings(names)
			if len(names) == 0 {
				fmt.Fprintln(stdout, "  (no parameters)")
			} else {
				for _, name := range names {
					pMap, _ := props[name].(map[string]any)
					typ, _ := pMap["type"].(string)
					pDesc, _ := pMap["description"].(string)
					reqTag := ""
					if reqSet[name] {
						reqTag = ", required"
					}
					if pDesc != "" {
						fmt.Fprintf(stdout, "  --%s <%s%s>  %s\n", name, typ, reqTag, pDesc)
					} else {
						fmt.Fprintf(stdout, "  --%s <%s%s>\n", name, typ, reqTag)
					}
				}
			}
			fmt.Fprintln(stdout)
		}
		if matched == 0 {
			fmt.Fprintf(stderr, "mako-plugin: no matching tool for %s %s\n", pluginID, toolFilter)
			return 1
		}
		return 0

	case "call":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: mako-plugin call <plugin-id> <tool-id> [--json <json|->] [--<param> <value|-> ...]")
			return 2
		}
		pluginID, toolID := rest[0], rest[1]
		if !allowEnv(pluginID, toolID) {
			fmt.Fprintf(stderr, "mako-plugin: tool %s %s is not enabled in this environment\n", pluginID, toolID)
			return 1
		}
		argTokens := rest[2:]

		var argsJSON json.RawMessage
		if len(argTokens) == 0 {
			argsJSON = json.RawMessage(`{}`)
		} else if len(argTokens) >= 1 && (argTokens[0] == "--json" || strings.HasPrefix(argTokens[0], "--json=")) {
			var raw string
			if v, ok := strings.CutPrefix(argTokens[0], "--json="); ok {
				raw = v
			} else {
				if len(argTokens) < 2 {
					fmt.Fprintln(stderr, "mako-plugin call: --json requires a JSON payload or '-' for stdin")
					return 2
				}
				raw = argTokens[1]
			}
			if raw == "-" {
				b, err := io.ReadAll(io.LimitReader(stdin, 3<<20))
				if err != nil {
					fmt.Fprintln(stderr, "mako-plugin call:", err)
					return 1
				}
				raw = strings.TrimSpace(string(b))
			}
			if !json.Valid([]byte(raw)) {
				fmt.Fprintln(stderr, "mako-plugin call: invalid JSON argument")
				return 2
			}
			argsJSON = json.RawMessage(raw)
		} else {
			var paramTypes map[string]string
			if listResp, err := dialAgentCLI(socket, agentcli.Request{
				Session:  sessionID,
				Token:    token,
				Op:       "plugin_list",
				PluginID: pluginID,
			}); err == nil && listResp.OK {
				for _, tl := range listResp.Tools {
					if tl.ID == toolID {
						if props, ok := tl.Schema["properties"].(map[string]any); ok {
							paramTypes = make(map[string]string, len(props))
							for k, v := range props {
								if m, ok := v.(map[string]any); ok {
									if t, ok := m["type"].(string); ok {
										paramTypes[k] = t
									}
								}
							}
						}
						break
					}
				}
			}
			parsed, err := parsePluginCallFlags(argTokens, paramTypes, stdin)
			if err != nil {
				fmt.Fprintln(stderr, "mako-plugin call:", err)
				return 2
			}
			b, err := json.Marshal(parsed)
			if err != nil {
				fmt.Fprintln(stderr, "mako-plugin call:", err)
				return 1
			}
			argsJSON = b
		}

		resp, err := dialAgentCLI(socket, agentcli.Request{
			Session:  sessionID,
			Token:    token,
			Op:       "plugin_call",
			PluginID: pluginID,
			ToolID:   toolID,
			Args:     argsJSON,
		})
		if err != nil {
			fmt.Fprintln(stderr, "mako-plugin:", err)
			return 1
		}
		if !resp.OK {
			fmt.Fprintln(stderr, "mako-plugin:", resp.Error)
			return 1
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, resp.Output, "", "  "); err == nil {
			_, _ = stdout.Write(append(pretty.Bytes(), '\n'))
		} else {
			_, _ = stdout.Write(append(resp.Output, '\n'))
		}
		return 0

	default:
		fmt.Fprintf(stderr, "mako-plugin: unknown subcommand %q\n%s", sub, helpText)
		return 2
	}
}

func parsePluginCallFlags(tokens []string, paramTypes map[string]string, stdin io.Reader) (map[string]any, error) {
	out := map[string]any{}
	stdinUsed := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "--") || len(tok) <= 2 {
			return nil, fmt.Errorf("unexpected argument %q (expected --param value or --json '{...}')", tok)
		}
		body := tok[2:]
		key, val, hasEq := strings.Cut(body, "=")
		if !hasEq {
			if paramTypes[key] == "boolean" && (i+1 >= len(tokens) || strings.HasPrefix(tokens[i+1], "--")) {
				out[key] = true
				continue
			}
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("flag --%s requires a value", key)
			}
			i++
			val = tokens[i]
		}
		if val == "-" {
			if stdinUsed {
				return nil, fmt.Errorf("stdin ('-') can only be used once per call")
			}
			stdinUsed = true
			b, err := io.ReadAll(io.LimitReader(stdin, 3<<20))
			if err != nil {
				return nil, err
			}
			val = string(b)
		}
		coerced, err := coercePluginParam(val, paramTypes[key])
		if err != nil {
			return nil, fmt.Errorf("--%s: %w", key, err)
		}
		out[key] = coerced
	}
	return out, nil
}

func coercePluginParam(raw, typ string) (any, error) {
	switch typ {
	case "boolean":
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("expected boolean, got %q", raw)
		}
		return b, nil
	case "integer":
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", raw)
		}
		return n, nil
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return nil, fmt.Errorf("expected number, got %q", raw)
		}
		return f, nil
	case "array", "object":
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, fmt.Errorf("expected JSON %s: %w", typ, err)
		}
		return v, nil
	default:
		return raw, nil
	}
}
