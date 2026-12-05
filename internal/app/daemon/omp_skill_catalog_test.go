package daemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestOMPPrelaunchCommandsUseConfiguredScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OPENAI_API_KEY", "ambient-key-must-not-reach-probe")
	project := filepath.Join(home, "repo")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "omp")
	script := `#!/bin/sh
set -eu
[ "$(pwd -P)" = "$(cd "$PI_CODING_AGENT_DIR" && pwd -P)" ]
[ -z "${OPENAI_API_KEY-}${GITHUB_TOKEN-}" ]
case " $* " in
  *' --profile=work-profile '*) ;;
  *) exit 1 ;;
esac
case " $* " in
  *' --hook '*|*' --api-key '*|*' --resume '*) exit 1 ;;
esac
printf '%s\n' 'startup diagnostic, not a command'
IFS= read -r request
case "$request" in *'"method":"initialize"'*) ;; *) exit 1 ;; esac
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
IFS= read -r request
case "$request" in *'"method":"session/new"'*) ;; *) exit 1 ;; esac
case "$request" in *'"mcpServers":[]'*) ;; *) exit 1 ;; esac
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"probe"}}'
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"not-probe","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"skill:unrelated","description":"From another session"}]}}}'
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"probe","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"model","description":"Select model"},{"name":"skill:local/tool","description":"Project skill","input":{"hint":"task"}}]}}}'
IFS= read -r unexpected && exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "local", Agents: map[string]agentspec.Agent{
		"omp": {
			Command:  []string{bin, "acp"},
			Protocol: agentspec.ProtocolACP,
			Args:     []string{"--hook", "project-hook", "--resume", "old-session", "--api-key", "configured-key"},
			Env:      map[string]string{"PI_CODING_AGENT_DIR": home},
			Profiles: []agentspec.Profile{{
				Name: "work",
				Args: []string{"--profile", "work-profile"},
				Env:  map[string]string{"PI_CODING_AGENT_DIR": project, "GITHUB_TOKEN": "keychain://never-read"},
			}},
		},
	}}, slog.New(slog.DiscardHandler))
	serve := func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleListCommands(t.Context(), st, env)
	}
	stream, done := ask(t, serve, protocol.TypeListCommands, &protocol.ListCommands{
		NodeId: "local", Agent: "omp", Profile: "work", Project: "~/repo",
	})
	env, err := stream.Recv()
	if err != nil {
		select {
		case handlerErr := <-done:
			t.Fatalf("list commands: %v (handler: %v)", err, handlerErr)
		default:
			t.Fatal(err)
		}
	}
	got, err := protocol.Body[*protocol.Commands](env)
	if err != nil {
		t.Fatal(err)
	}
	cmds := got.GetCommands()
	if len(cmds) != 1 || cmds[0].GetName() != "skill:local/tool" || cmds[0].GetDescription() != "Project skill" || cmds[0].GetArgs() != "task" {
		t.Fatalf("unexpected skill catalog: %v", got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	_, done = ask(t, serve, protocol.TypeListCommands, &protocol.ListCommands{
		SessionId: "unknown", Agent: "omp", Profile: "work", Project: "~/repo",
	})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "unknown session unknown") {
		t.Fatalf("ListCommands with session ID must not fall back to discovery: %v", err)
	}
}
