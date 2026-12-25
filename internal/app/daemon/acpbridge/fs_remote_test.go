package acpbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/acp-go/acp1"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

func TestReadTextFileNonLocalRemoteACPRequiresApproval(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("MAKO_HOME", cfgDir)
	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{ConfigDir: cfgDir},
	})

	proj := t.TempDir()
	secretPath := filepath.Join(proj, "notes.txt")
	if err := os.WriteFile(secretPath, []byte("workspace-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-local remote ACP endpoint (off-machine hostname / non-loopback IP):
	// ReadTextFile must enforce promptWhenUnmatched=true, failing closed in a
	// non-interactive session when no explicit allow policy matches.
	remoteBridge := &Bridge{
		mgr:       mgr,
		agentName: "remote-acp",
		project:   proj,
		roots:     []string{proj},
		launch: agentspec.Launch{
			Protocol: agentspec.ProtocolACP,
			ACP: &agentspec.ACPSettings{
				Transport: agentspec.ACPTransportHTTP,
				Endpoint:  "https://remote.example/acp",
				AllowFS:   true,
			},
		},
	}
	if _, err := remoteBridge.ReadTextFile(t.Context(), &acp1.ReadTextFileRequest{Path: secretPath}); err == nil || !strings.Contains(err.Error(), "requires user approval") {
		t.Fatalf("non-local remote ReadTextFile = %v, want approval requirement error", err)
	}

	// Local loopback endpoint ACP still reads workspace files without unmatched prompt.
	loopbackBridge := &Bridge{
		mgr:       mgr,
		agentName: "local-acp",
		project:   proj,
		roots:     []string{proj},
		launch: agentspec.Launch{
			Protocol: agentspec.ProtocolACP,
			ACP: &agentspec.ACPSettings{
				Transport: agentspec.ACPTransportHTTP,
				Endpoint:  "http://127.0.0.1:41234/acp",
				AllowFS:   true,
			},
		},
	}
	resp, err := loopbackBridge.ReadTextFile(t.Context(), &acp1.ReadTextFileRequest{Path: secretPath})
	if err != nil {
		t.Fatalf("loopback ReadTextFile failed: %v", err)
	}
	if resp.Content != "workspace-secret\n" {
		t.Fatalf("loopback ReadTextFile content = %q", resp.Content)
	}

	// Stdio ACP continues reading workspace files without unmatched prompt.
	stdioBridge := &Bridge{
		mgr:       mgr,
		agentName: "stdio-acp",
		project:   proj,
		roots:     []string{proj},
		launch: agentspec.Launch{
			Protocol: agentspec.ProtocolACP,
			Command:  []string{"my-acp"},
			ACP:      &agentspec.ACPSettings{AllowFS: true},
		},
	}
	resp, err = stdioBridge.ReadTextFile(t.Context(), &acp1.ReadTextFileRequest{Path: secretPath})
	if err != nil {
		t.Fatalf("stdio ReadTextFile failed: %v", err)
	}
	if resp.Content != "workspace-secret\n" {
		t.Fatalf("stdio ReadTextFile content = %q", resp.Content)
	}
}
