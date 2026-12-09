package proto

import (
	"maps"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
)

type resolvedMCPServer struct {
	name    string
	isStdio bool
	command string
	args    []string
	env     [][2]string
	url     string
	headers [][2]string
}

func resolveMCPServers(servers []agent.Server, allowStdio, allowHTTP, requireAbsCmd bool) []resolvedMCPServer {
	if len(servers) == 0 {
		return nil
	}
	out := make([]resolvedMCPServer, 0, len(servers))
	seen := make(map[string]bool, len(servers))
	for _, srv := range servers {
		if srv.ID == "" || seen[srv.ID] {
			continue
		}
		seen[srv.ID] = true
		if srv.Command != "" {
			if !allowStdio {
				continue
			}
			cmdPath := srv.Command
			if !filepath.IsAbs(cmdPath) {
				if resolved, err := exec.LookPath(cmdPath); err == nil {
					cmdPath = resolved
				}
			}
			if requireAbsCmd && !filepath.IsAbs(cmdPath) {
				continue
			}
			env := make([][2]string, 0, len(srv.Env))
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, [2]string{k, srv.Env[k]})
			}
			out = append(out, resolvedMCPServer{
				name:    srv.ID,
				isStdio: true,
				command: cmdPath,
				args:    srv.ArgList(),
				env:     env,
			})
		} else if srv.URL != "" && allowHTTP {
			var headers [][2]string
			if srv.BearerToken != "" {
				headers = append(headers, [2]string{"Authorization", "Bearer " + srv.BearerToken})
			}
			out = append(out, resolvedMCPServer{
				name:    srv.ID,
				url:     srv.URL,
				headers: headers,
			})
		}
	}
	return out
}

// BuildV1MCPServers translates Mako MCP server specs into ACP v1 MCPServer
// entries honoring the agent's advertised MCPCapabilities.
func BuildV1MCPServers(servers []agent.Server, caps *acp1.MCPCapabilities) []acp1.MCPServer {
	resolved := resolveMCPServers(servers, true, caps.GetHTTP(), false)
	if len(resolved) == 0 {
		return nil
	}
	out := make([]acp1.MCPServer, 0, len(resolved))
	for _, s := range resolved {
		if s.isStdio {
			env := make([]acp1.EnvVariable, 0, len(s.env))
			for _, kv := range s.env {
				env = append(env, acp1.EnvVariable{Name: kv[0], Value: kv[1]})
			}
			out = append(out, acp1.NewMCPServer(acp1.MCPServerStdio{
				Name:    s.name,
				Command: s.command,
				Args:    s.args,
				Env:     env,
			}))
		} else {
			var headers []acp1.HTTPHeader
			for _, h := range s.headers {
				headers = append(headers, acp1.HTTPHeader{Name: h[0], Value: h[1]})
			}
			out = append(out, acp1.NewMCPServer(acp1.MCPServerHTTP{
				Name:    s.name,
				URL:     s.url,
				Headers: headers,
			}))
		}
	}
	return out
}

// BuildV2MCPServers translates Mako MCP server specs into ACP v2 MCPServer
// entries honoring the agent's advertised MCPCapabilities. Relative stdio
// commands that cannot be resolved via PATH are skipped because ACP v2 rejects
// non-absolute stdio commands with -32602.
func BuildV2MCPServers(servers []agent.Server, caps *acp2.MCPCapabilities) []acp2.MCPServer {
	if len(servers) == 0 || caps == nil {
		return nil
	}
	resolved := resolveMCPServers(servers, caps.GetStdio() != nil, caps.GetHTTP() != nil, true)
	if len(resolved) == 0 {
		return nil
	}
	out := make([]acp2.MCPServer, 0, len(resolved))
	for _, s := range resolved {
		if s.isStdio {
			env := make([]acp2.EnvVariable, 0, len(s.env))
			for _, kv := range s.env {
				env = append(env, acp2.EnvVariable{Name: kv[0], Value: kv[1]})
			}
			out = append(out, acp2.NewMCPServer(acp2.MCPServerStdio{
				Name:    s.name,
				Command: acp2.AbsolutePath(s.command),
				Args:    s.args,
				Env:     env,
			}))
		} else {
			var headers []acp2.HTTPHeader
			for _, h := range s.headers {
				headers = append(headers, acp2.HTTPHeader{Name: h[0], Value: h[1]})
			}
			out = append(out, acp2.NewMCPServer(acp2.MCPServerHTTP{
				Name:    s.name,
				URL:     s.url,
				Headers: headers,
			}))
		}
	}
	return out
}
