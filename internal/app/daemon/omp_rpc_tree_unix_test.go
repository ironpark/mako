//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOMPTreeForkSidecarProcessGroupCleanup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	stage := t.TempDir()
	project := t.TempDir()
	sourcePath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-fork-src")

	// Fake omp binary that spawns a background child in the same process group,
	// writes the child PID, sends an OMP RPC ready frame, and rejects get_state
	// so ompTreeForkSidecar closes the client and tears down the process group.
	ompBin := filepath.Join(binDir, "omp")
	script := fmt.Sprintf(`#!/bin/sh
sleep 60 &
echo $! > %q
printf '{"type":"ready","protocolVersion":1}\n'
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  printf '{"type":"response","id":"%%s","command":"get_state","success":false,"error":"forced sidecar failure"}\n' "$id"
  sleep 60
done
`, pidFile)
	if err := os.WriteFile(ompBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{
		NodeID: "node-fork-pg",
		Agents: map[string]agentspec.Agent{
			"omp": {
				Protocol: agentspec.ProtocolOMPRPC,
				Command:  []string{ompBin},
			},
		},
	}, nil)
	source := &sessionstore.Record{
		ID: "sess-fork-src",
		Def: sessionstore.Definition{
			Request:  &protocol.OpenSession{Agent: "omp", Project: project},
			Agent:    "omp",
			Protocol: agentspec.ProtocolOMPRPC,
			Headless: true,
		},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-fork-src",
			TranscriptPath: sourcePath,
		},
	}

	rawLaunch, rerr := recordResolveLaunch(source, source.Def.Request, source.Def.Request.GetEnv(), d.agents())
	if rerr != nil {
		t.Fatalf("recordResolveLaunch: %v", rerr)
	}
	cl := mustCheckTestLaunch(t, d, "omp", project, rawLaunch)
	_, _, err := d.ompTreeForkSidecar(t.Context(), cl, source, stage, "a")
	if err == nil || !strings.Contains(err.Error(), "forced sidecar failure") {
		t.Fatalf("ompTreeForkSidecar err = %v, want forced sidecar failure", err)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid file: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", rawPID, err)
	}

	// omprpc.Start puts the sidecar in its own process group and Close sends
	// SIGTERM -> SIGKILL to -pgid, so the background sleep child must be gone.
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("descendant pid %d survived ompTreeForkSidecar Close (kill 0 err=%v)", childPID, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
