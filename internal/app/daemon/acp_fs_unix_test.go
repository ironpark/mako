//go:build unix

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestACPV1FSReadRejectsFIFOWithoutHanging(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"v1optin": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1, AllowFS: true},
		},
	})
	fifoPath := filepath.Join(project, "hang.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "v1optin", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	b := d.acpBridge(s.ID())
	if b == nil {
		t.Fatal("missing acp bridge")
	}
	_, err = b.readTextFile(t.Context(), &acp1.ReadTextFileRequest{
		SessionID: acp1.SessionID(b.acpSessionID.Load()),
		Path:      fifoPath,
	})
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readTextFile on FIFO returned %v, want 'not a regular file'", err)
	}
}
