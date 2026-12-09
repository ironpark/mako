package agentspec

import (
	"encoding/json"
	"errors"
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

// mako can't confine an agent it only dials, so a sandbox it would run in
// fails to resolve rather than being ignored (#172), whether the agent or
// its profile asks for one. A stdio ACP agent keeps its sandbox.
func TestResolveRefusesASandboxOnAnEndpointOnlyACPAgent(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "acp-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	endpoint := &ACPSettings{Transport: ACPTransportUnix, Endpoint: filepath.Join(t.TempDir(), "acp.sock")}
	configured := map[string]Agent{
		"boxed": {Protocol: ProtocolACP, ACP: endpoint, Sandbox: SandboxWorkspace,
			Profiles: []Profile{{Name: "open", Sandbox: SandboxOff}}},
		"plain": {Protocol: ProtocolACP, ACP: endpoint,
			Profiles: []Profile{{Name: "boxed", Sandbox: SandboxWorkspaceSSH}}},
		"stdio": {Protocol: ProtocolACP, Command: []string{bin}, Sandbox: SandboxWorkspace},
	}
	for _, target := range []string{"boxed", "plain:boxed"} {
		name, profile := SplitTarget(target)
		if _, err := Resolve(name, profile, nil, nil, configured); !errors.Is(err, ErrSandboxEndpoint) {
			t.Errorf("Resolve(%s) = %v, want ErrSandboxEndpoint", target, err)
		}
	}
	for _, target := range []string{"boxed:open", "plain"} {
		name, profile := SplitTarget(target)
		l, err := Resolve(name, profile, nil, nil, configured)
		if err != nil || l.Sandbox != "" || !l.IsRemoteACP() || !l.Launchable() {
			t.Errorf("Resolve(%s) = %+v, %v; want an unsandboxed endpoint launch", target, l, err)
		}
	}
	l, err := Resolve("stdio", "", nil, nil, configured)
	if err != nil || l.Sandbox != SandboxWorkspace || l.IsRemoteACP() {
		t.Fatalf("Resolve(stdio) = %+v, %v; want a sandboxed command launch", l, err)
	}
}

func TestResolveRefusesRelativeUnixACPEndpoint(t *testing.T) {
	for _, transport := range []string{ACPTransportUnix, ACPTransportUnixHTTP} {
		configured := map[string]Agent{
			"rel": {Protocol: ProtocolACP, ACP: &ACPSettings{Transport: transport, Endpoint: "../acp.sock"}},
		}
		if _, err := Resolve("rel", "", nil, nil, configured); err == nil {
			t.Errorf("Resolve(%s relative endpoint) = nil, want error", transport)
		}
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

	// Wrapper command under omp-rpc strips acp for native RPC and inserts acp
	// right after omp for per-launch OMP ACP while leaving wrapper args intact.
	configured["omp"] = Agent{
		Command:  []string{bin, "exec", "--", "omp", "acp", "--allow-home"},
		Protocol: ProtocolOMPRPC,
	}
	opts.OmpAcp = false
	rpcLaunch, err := ResolveWith("omp", "", nil, nil, opts, configured)
	if err != nil {
		t.Fatal(err)
	}
	if rpcLaunch.Protocol != ProtocolOMPRPC ||
		!slices.Equal(rpcLaunch.Command, []string{bin, "exec", "--", "omp", "--allow-home", "--mode", "rpc-ui"}) {
		t.Fatalf("wrapper OMP RPC launch = %+v", rpcLaunch)
	}
	opts.OmpAcp = true
	acpFromRPC, err := ResolveWith("omp", "", nil, nil, opts, configured)
	if err != nil {
		t.Fatal(err)
	}
	if !acpFromRPC.IsACP() ||
		!slices.Equal(acpFromRPC.Command, []string{bin, "exec", "--", "omp", "acp", "--allow-home"}) {
		t.Fatalf("wrapper OMP ACP-from-RPC launch = %+v", acpFromRPC)
	}
}

func TestWithOMPACPSubcommand(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		on   bool
		want []string
	}{
		{
			name: "nil input on",
			in:   nil,
			on:   true,
			want: nil,
		},
		{
			name: "empty input off",
			in:   []string{},
			on:   false,
			want: []string{},
		},
		{
			name: "bare omp on",
			in:   []string{"omp"},
			on:   true,
			want: []string{"omp", "acp"},
		},
		{
			name: "bare omp off",
			in:   []string{"omp"},
			on:   false,
			want: []string{"omp"},
		},
		{
			name: "bare omp with args on",
			in:   []string{"omp", "--allow-home", "--no-lsp"},
			on:   true,
			want: []string{"omp", "acp", "--allow-home", "--no-lsp"},
		},
		{
			name: "bare omp already has acp on",
			in:   []string{"omp", "acp", "--allow-home"},
			on:   true,
			want: []string{"omp", "acp", "--allow-home"},
		},
		{
			name: "bare omp remove acp preserving args",
			in:   []string{"omp", "acp", "--allow-home"},
			on:   false,
			want: []string{"omp", "--allow-home"},
		},
		{
			name: "unix full path on",
			in:   []string{"/usr/local/bin/omp", "--verbose"},
			on:   true,
			want: []string{"/usr/local/bin/omp", "acp", "--verbose"},
		},
		{
			name: "unix full path remove acp",
			in:   []string{"/usr/local/bin/omp", "acp", "--verbose"},
			on:   false,
			want: []string{"/usr/local/bin/omp", "--verbose"},
		},
		{
			name: "windows omp.exe on",
			in:   []string{`C:\Users\dev\bin\omp.exe`, "--flag"},
			on:   true,
			want: []string{`C:\Users\dev\bin\omp.exe`, "acp", "--flag"},
		},
		{
			name: "windows omp.exe remove acp",
			in:   []string{`C:\Users\dev\bin\OMP.EXE`, "acp", "--flag"},
			on:   false,
			want: []string{`C:\Users\dev\bin\OMP.EXE`, "--flag"},
		},
		{
			name: "env wrapper with assignment on",
			in:   []string{"env", "FOO=1", "OMP_BIN=/usr/local/bin/omp", "omp", "--allow-home"},
			on:   true,
			want: []string{"env", "FOO=1", "OMP_BIN=/usr/local/bin/omp", "omp", "acp", "--allow-home"},
		},
		{
			name: "env wrapper remove acp",
			in:   []string{"env", "FOO=1", "omp", "acp", "--allow-home"},
			on:   false,
			want: []string{"env", "FOO=1", "omp", "--allow-home"},
		},
		{
			name: "mise exec wrapper on",
			in:   []string{"mise", "exec", "--", "omp", "--allow-home"},
			on:   true,
			want: []string{"mise", "exec", "--", "omp", "acp", "--allow-home"},
		},
		{
			name: "mise exec wrapper already has acp",
			in:   []string{"mise", "exec", "--", "/opt/omp/bin/omp", "acp", "--allow-home"},
			on:   true,
			want: []string{"mise", "exec", "--", "/opt/omp/bin/omp", "acp", "--allow-home"},
		},
		{
			name: "mise exec wrapper remove acp",
			in:   []string{"mise", "exec", "--", "/opt/omp/bin/omp", "acp", "--allow-home"},
			on:   false,
			want: []string{"mise", "exec", "--", "/opt/omp/bin/omp", "--allow-home"},
		},
		{
			name: "npx wrapper on",
			in:   []string{"npx", "-y", "omp", "--flag"},
			on:   true,
			want: []string{"npx", "-y", "omp", "acp", "--flag"},
		},
		{
			name: "custom launcher fallback on",
			in:   []string{"/tmp/omp-launcher", "--flag"},
			on:   true,
			want: []string{"/tmp/omp-launcher", "acp", "--flag"},
		},
		{
			name: "custom launcher fallback remove acp",
			in:   []string{"/tmp/omp-launcher", "acp", "--flag"},
			on:   false,
			want: []string{"/tmp/omp-launcher", "--flag"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var input []string
			if tc.in != nil {
				// Allocate extra capacity to catch any in-place slice mutation.
				input = make([]string, len(tc.in), len(tc.in)+4)
				copy(input, tc.in)
			}
			snapshot := slices.Clone(input)
			got := WithOMPACPSubcommand(input, tc.on)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("WithOMPACPSubcommand(%q, %v) = %q, want %q", tc.in, tc.on, got, tc.want)
			}
			if !slices.Equal(input, snapshot) {
				t.Fatalf("input slice mutated: got %q, want %q", input, snapshot)
			}
			if len(got) > 0 && len(input) > 0 {
				got[0] = "mutated"
				if input[0] == "mutated" {
					t.Fatal("returned slice aliases caller's backing array")
				}
			}
		})
	}
}

func TestLookupClonesBuiltinCommand(t *testing.T) {
	a, ok := Lookup("omp", nil)
	if !ok {
		t.Fatal("expected builtin omp")
	}
	a.Command[0] = "mutated"
	if Builtin["omp"][0] != "omp" {
		t.Fatalf("Builtin[omp] mutated via Lookup(nil): %q", Builtin["omp"])
	}

	b, ok := Lookup("omp", map[string]Agent{"omp": {Args: []string{"--flag"}}})
	if !ok {
		t.Fatal("expected configured omp with default command")
	}
	b.Command[0] = "mutated-again"
	if Builtin["omp"][0] != "omp" {
		t.Fatalf("Builtin[omp] mutated via configured Lookup: %q", Builtin["omp"])
	}
}
