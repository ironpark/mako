package helper

import (
	"cmp"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

var (
	mcpInheritedDeniedEnv = map[string]bool{
		"MAKO_SESSION": true, "AGENT_MAKO_SESSION": true, agentcli.AgentMCPTokenEnv: true,
		"ENV": true, "BASH_ENV": true, "ZDOTDIR": true, "PROMPT_COMMAND": true,
		"FPATH": true, "SHELLOPTS": true, "IFS": true, "PS4": true,
		"NODE_OPTIONS": true, "NODE_PATH": true, "PYTHONPATH": true, "PYTHONSTARTUP": true,
		"PYTHONHOME": true, "PERL5OPT": true, "PERL5LIB": true, "PERLLIB": true,
		"RUBYOPT": true, "RUBYLIB": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true,
		"JDK_JAVA_OPTIONS": true, "ELECTRON_RUN_AS_NODE": true,
		"OPENSSL_CONF": true, "OPENSSL_ENGINES": true, "GCONV_PATH": true, "GLIBC_TUNABLES": true,
	}
	mcpInheritedDeniedPrefixes = []string{"LD_", "DYLD_", "BASH_FUNC_"}
)

// RunAgentMCPExec is the agent-mcp-exec launcher: <socket> <server-id>.
// It writes nothing to stdout, which is the MCP server's protocol stream.
func RunAgentMCPExec(args []string, stderr io.Writer) error {
	if len(args) != 2 || args[0] == "" || args[1] == "" {
		return errors.New("usage: agent-mcp-exec <agent-cli.sock> <server-id>")
	}
	socket, id := args[0], args[1]
	session := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	token := cmp.Or(os.Getenv(agentcli.AgentMCPTokenEnv), agentcli.ReadAgentToken(socket, session))
	if session == "" || token == "" {
		return errors.New("missing the session's credentials")
	}
	resp, err := dialAgentCLI(socket, agentcli.Request{Session: session, Token: token, Op: "mcp_exec", Server: id})
	if err != nil {
		return err
	}
	if !resp.OK || resp.Exec == nil {
		return errors.New(cmp.Or(resp.Error, "the daemon did not give the server"))
	}
	return execMCPServer(resp.Exec, stderr)
}

func mcpServerEnv(spec *agentcli.MCPExecSpec) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(spec.Env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, over := spec.Env[k]; over {
			continue
		}
		upper := strings.ToUpper(k)
		if mcpInheritedDeniedEnv[upper] {
			continue
		}
		denied := false
		for _, p := range mcpInheritedDeniedPrefixes {
			if strings.HasPrefix(upper, p) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		out = append(out, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		out = append(out, k+"="+spec.Env[k])
	}
	return out
}
