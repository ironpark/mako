package helper

import (
	"bytes"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

// A hook the agent waits on at each call of its model prints the message the
// daemon has for it, and otherwise nothing, before long.
func TestInjectingHookPrintsAMessageOrNothing(t *testing.T) {
	const output = `{"injectSteps":[{"userMessage":"hi"}]}`
	call := `{"hook_event_name":"PreInvocation","invocationNum":1}`
	for _, c := range []struct {
		name  string
		args  []string
		input string
		serve func(conn net.Conn, n int) // nil for no daemon
		want  string
		max   time.Duration
	}{
		{name: "a message", args: []string{"PreInvocation", "--agent", "agy", "--inject"}, input: call, want: output,
			serve: func(conn net.Conn, _ int) {
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Output: json.RawMessage(output)})
			}},
		{name: "none", args: []string{"PreInvocation", "--agent", "agy", "--inject"}, input: call,
			serve: func(net.Conn, int) {}, max: time.Second},
		{name: "a daemon that hangs", args: []string{"PreInvocation", "--agent", "agy", "--inject"}, input: call,
			serve: func(net.Conn, int) { time.Sleep(4 * time.Second) }, max: 3 * time.Second},
		{name: "a daemon that is gone", args: []string{"PreInvocation", "--agent", "agy", "--inject"}, input: call, max: 2500 * time.Millisecond},
		{name: "a daemon that is leaving", args: []string{"PreInvocation", "--agent", "agy", "--inject"}, input: call,
			serve: func(conn net.Conn, _ int) { _ = json.NewEncoder(conn).Encode(agentcli.HookReply{Retry: true}) }, max: 3500 * time.Millisecond},
		{name: "a hook that takes none", args: []string{"PostToolUse", "--agent", "agy"}, input: `{}`,
			serve: func(conn net.Conn, _ int) {
				_ = json.NewEncoder(conn).Encode(agentcli.HookReply{Output: json.RawMessage(output)})
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			runDir := shortSockDir(t)
			sock := filepath.Join(runDir, agentcli.HooksSock)
			writeTestHookToken(t, runDir, "s1", "tok")
			t.Setenv("MAKO_SESSION", "s1")
			inject := make(chan bool, 64)
			if c.serve != nil {
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go func() {
					for n := 0; ; n++ {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						var msg agentcli.HookMessage
						if json.NewDecoder(conn).Decode(&msg) == nil {
							inject <- msg.Inject
							c.serve(conn, n)
						}
						_ = conn.Close()
					}
				}()
			}
			var out bytes.Buffer
			start := time.Now()
			RunHook(append([]string{sock}, c.args...), strings.NewReader(c.input), &out)
			if got := strings.TrimSpace(out.String()); got != c.want {
				t.Fatalf("printed %q, want %q", got, c.want)
			}
			if took := time.Since(start); c.max > 0 && took > c.max {
				t.Fatalf("took %v", took)
			}
			if c.serve != nil && <-inject != (c.args[len(c.args)-1] == "--inject") {
				t.Fatal("the daemon is told wrong whether the hook prints")
			}
		})
	}
}

// Arguments that do not read never deny: only a hook that decides does.
func TestMalformedInjectingHookIsSilent(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	RunHook([]string{"/nowhere/hooks.sock", "Stop", "--inject=yes"}, strings.NewReader(`{}`), &out)
	if out.Len() != 0 {
		t.Fatalf("printed %q", out.String())
	}
}
