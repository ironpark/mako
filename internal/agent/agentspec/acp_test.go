package agentspec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolveACPAgent(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "my-acp-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{
		"protocol": "acp",
		"command": ["` + filepath.ToSlash(bin) + `", "--acp"],
		"model": "gpt-5",
		"effort": "high",
		"permission": "plan",
		"sandbox": "workspace",
		"acp": {"version": "v2", "allow_fs": true, "allow_terminal": false, "auth_method": "oauth"}
	}`
	var a Agent
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatal(err)
	}
	if !a.IsACP() {
		t.Fatal("expected IsACP() == true")
	}
	if err := a.ValidateProtocol(); err != nil {
		t.Fatalf("ValidateProtocol: %v", err)
	}
	launch, err := Resolve("custom-acp", "", nil, nil, map[string]Agent{"custom-acp": a})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !launch.IsACP() || launch.Model != "gpt-5" || launch.Effort != "high" || launch.Permission != "plan" || launch.Sandbox != SandboxWorkspace {
		t.Fatalf("unexpected launch: %+v", launch)
	}
	if launch.ACP == nil || launch.ACP.Version != "v2" || !launch.ACP.AllowFS || launch.ACP.AllowTerminal || launch.ACP.AuthMethod != "oauth" {
		t.Fatalf("unexpected launch.ACP: %+v", launch.ACP)
	}

	// Unknown protocol and unknown acp.version are rejected.
	badProto := Agent{Command: []string{bin}, Protocol: "bogus"}
	if _, err := Resolve("bad", "", nil, nil, map[string]Agent{"bad": badProto}); err == nil {
		t.Fatal("expected error for unknown protocol")
	}
	badVer := Agent{Command: []string{bin}, Protocol: "acp", ACP: &ACPSettings{Version: "v99"}}
	if _, err := Resolve("badv", "", nil, nil, map[string]Agent{"badv": badVer}); err == nil {
		t.Fatal("expected error for unknown acp.version")
	}

	remote := Agent{
		Protocol: "acp",
		ACP:      &ACPSettings{Transport: ACPTransportHTTP, Endpoint: "http://127.0.0.1:9999/acp"},
	}
	remoteAgents := map[string]Agent{"remote-acp": remote}
	if !On("remote-acp", remoteAgents) {
		t.Fatal("expected remote non-stdio ACP agent with empty Command to be On")
	}
	remoteLaunch, err := Resolve("remote-acp", "", nil, nil, remoteAgents)
	if err != nil {
		t.Fatalf("Resolve remote ACP: %v", err)
	}
	if len(remoteLaunch.Command) != 0 || remoteLaunch.ACP == nil || remoteLaunch.ACP.Transport != ACPTransportHTTP || remoteLaunch.ACP.Endpoint != "http://127.0.0.1:9999/acp" {
		t.Fatalf("unexpected remote launch: %+v", remoteLaunch)
	}

	stdioEmpty := Agent{Protocol: "acp", ACP: &ACPSettings{Transport: ACPTransportStdio}}
	if _, err := Resolve("stdio-empty", "", nil, nil, map[string]Agent{"stdio-empty": stdioEmpty}); err == nil {
		t.Fatal("expected error for stdio ACP agent with empty Command")
	}
}

func TestResolveOMPACPPerLaunch(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent-wrapper")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	configured := map[string]Agent{
		"omp": {
			Command: []string{bin, "omp"},
			Args:    []string{"--allow-home"},
			Env:     map[string]string{"OMP_PROFILE": "base"},
			Profiles: []Profile{{
				Name:   "work",
				Effort: "high",
				Env:    map[string]string{"OMP_PROFILE": "work"},
			}},
		},
		"other": {Command: []string{bin}},
	}
	opts := ResolveOptions{Model: "provider/model", WorkDir: project, OmpAcp: true}
	launch, err := ResolveWith("omp", "work", nil, nil, opts, configured)
	if err != nil {
		t.Fatal(err)
	}
	if !launch.IsACP() || launch.ACP == nil || launch.ACP.Version != ACPVersion1 ||
		!slices.Equal(launch.Command, []string{bin, "omp", "acp", "--allow-home"}) {
		t.Fatalf("unexpected OMP ACP launch: %+v", launch)
	}
	if launch.Model != "provider/model" || launch.Effort != "high" ||
		launch.Dir != project || launch.Env["OMP_PROFILE"] != "work" {
		t.Fatalf("OMP ACP lost launch inputs: %+v", launch)
	}
	if _, err := ResolveWith("other", "", nil, nil, opts, configured); err == nil {
		t.Fatal("OMP ACP option accepted for another agent")
	}

	opts.OmpAcp = false
	pty, err := ResolveWith("omp", "work", nil, nil, opts, configured)
	if err != nil {
		t.Fatal(err)
	}
	if pty.IsACP() || !slices.Equal(pty.Command, []string{bin, "omp", "--allow-home"}) {
		t.Fatalf("default OMP launch changed: %+v", pty)
	}

	configured["omp"] = Agent{Command: []string{bin, "--configured-acp"}, Protocol: ProtocolACP, ACP: &ACPSettings{Version: ACPVersion2}}
	opts.OmpAcp = true
	launch, err = ResolveWith("omp", "", nil, nil, opts, configured)
	if err != nil {
		t.Fatal(err)
	}
	if launch.ACP == nil || launch.ACP.Version != ACPVersion2 || !slices.Equal(launch.Command, []string{bin, "--configured-acp"}) {
		t.Fatalf("configured OMP ACP launch changed: %+v", launch)
	}
}
