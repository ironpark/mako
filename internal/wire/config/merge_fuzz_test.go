package config

import (
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func buildValidFuzzAgent(name string, mode, cmdChoice, verChoice, sbChoice, flags, profChoice byte) agentspec.Agent {
	cmds := [][]string{
		{"agent-a"},
		{"/opt/agent-b", "--acp"},
	}
	if def, ok := agentspec.Builtin[name]; ok {
		cmds = append(cmds, def)
	}
	cmd := cmds[int(cmdChoice)%len(cmds)]

	vers := []string{"", agentspec.ACPVersionAuto, agentspec.ACPVersion1, agentspec.ACPVersion2, "1", "2"}
	ver := vers[int(verChoice)%len(vers)]

	sandboxes := []string{"", agentspec.SandboxOff, agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH}
	sb := sandboxes[int(sbChoice)%len(sandboxes)]

	allowFS := flags&1 != 0
	allowTerm := flags&2 != 0
	auth := ""
	if flags&4 != 0 {
		auth = "oauth"
	}
	model := ""
	if flags&8 != 0 {
		model = "model-a"
	} else if flags&16 != 0 {
		model = "model-b"
	}

	var a agentspec.Agent
	a.Model = model

	switch mode % 9 {
	case 0: // PTY
		a.Protocol = agentspec.ProtocolPTY
		a.Command = cmd
		a.Sandbox = sb
	case 1: // omp-rpc
		a.Protocol = agentspec.ProtocolOMPRPC
		a.Command = cmd
		a.Sandbox = sb
	case 2: // stdio ACP
		a.Protocol = agentspec.ProtocolACP
		a.Command = cmd
		a.Sandbox = sb
		a.ACP = acpSettingsPtr(normACP(agentspec.ProtocolACP, &agentspec.ACPSettings{
			Version:       ver,
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}))
	case 3: // HTTP + command (dynamic port discovery, empty endpoint)
		a.Protocol = agentspec.ProtocolACP
		a.Command = cmd
		a.Sandbox = sb
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     agentspec.ACPTransportHTTP,
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	case 4: // WS + command (explicit endpoint)
		a.Protocol = agentspec.ProtocolACP
		a.Command = cmd
		a.Sandbox = sb
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     "websocket",
			Endpoint:      "ws://127.0.0.1:7000/acp",
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	case 5: // Endpoint-only HTTP #1
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     agentspec.ACPTransportHTTP,
			Endpoint:      "http://127.0.0.1:8080/acp",
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	case 6: // Endpoint-only HTTP #2
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     agentspec.ACPTransportHTTP,
			Endpoint:      "http://127.0.0.1:9090/acp",
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	case 7: // Endpoint-only Unix
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     agentspec.ACPTransportUnix,
			Endpoint:      "/tmp/mako-acp-1.sock",
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	case 8: // Endpoint-only Unix-HTTP
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{
			Version:       ver,
			Transport:     agentspec.ACPTransportUnixHTTP,
			Endpoint:      "/tmp/mako-acp-2.sock",
			AllowFS:       allowFS,
			AllowTerminal: allowTerm,
			AuthMethod:    auth,
		}
	}

	// Build profiles that are valid (Confinable) for this agent.
	profSandboxes := []string{"", agentspec.SandboxOff}
	if !a.IsRemoteACP() {
		profSandboxes = append(profSandboxes, agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH)
	}
	if profChoice&1 != 0 {
		a.Profiles = append(a.Profiles, agentspec.Profile{
			Name:    "work",
			Model:   model,
			Sandbox: profSandboxes[int(profChoice>>1)%len(profSandboxes)],
		})
	}
	if profChoice&8 != 0 {
		a.Profiles = append(a.Profiles, agentspec.Profile{
			Name:    "extra",
			Sandbox: profSandboxes[int(profChoice>>4)%len(profSandboxes)],
		})
	}
	return a
}

func sameAgentModuloProfileOrder(name string, a, b agentspec.Agent) bool {
	if !SameAgentOwnFields(name, a, b) || len(a.Profiles) != len(b.Profiles) {
		return false
	}
	for _, pa := range a.Profiles {
		pb, ok := b.Profile(pa.Name)
		if !ok || !SameProfile(name, pa, pb) {
			return false
		}
	}
	return true
}

func assertValidMergedAgent(t *testing.T, label, name string, a agentspec.Agent) {
	t.Helper()
	if !a.Launchable() {
		t.Fatalf("%s (%s): merged agent is not Launchable: %+v (ACP=%+v)", label, name, a, a.ACP)
	}
	if err := a.ValidateProtocol(); err != nil {
		t.Fatalf("%s (%s): merged agent failed ValidateProtocol: %v (%+v, ACP=%+v)", label, name, err, a, a.ACP)
	}
	if !a.Confinable("") {
		t.Fatalf("%s (%s): merged agent base is not Confinable: %+v", label, name, a)
	}
	for _, p := range a.Profiles {
		if !a.Confinable(p.Name) {
			t.Fatalf("%s (%s): merged agent profile %q is not Confinable: agent=%+v prof=%+v", label, name, p.Name, a, p)
		}
	}
	if a.ACP != nil && *a.ACP == (agentspec.ACPSettings{}) {
		t.Fatalf("%s (%s): all-zero ACPSettings was not normalized to nil", label, name)
	}
}

func FuzzMergeAgentsACP(f *testing.F) {
	f.Add(byte(0), byte(0), byte(0), byte(0), byte(2), byte(0), byte(5), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0), byte(0))
	f.Add(byte(1), byte(2), byte(0), byte(0), byte(2), byte(2), byte(5), byte(1), byte(3), byte(7), byte(0), byte(1), byte(2), byte(3), byte(4), byte(5), byte(6), byte(7), byte(9))
	f.Add(byte(2), byte(5), byte(0), byte(1), byte(0), byte(1), byte(7), byte(2), byte(2), byte(15), byte(1), byte(2), byte(3), byte(1), byte(2), byte(3), byte(1), byte(2), byte(11))

	names := []string{"claude", "omp", "custom-acp"}
	f.Fuzz(func(t *testing.T, nameIdx, bMode, bCmd, bVer, bSb, bFlags, bProf, oMode, oCmd, oVer, oSb, oFlags, oProf, tMode, tCmd, tVer, tSb, tFlags, tProf byte) {
		name := names[int(nameIdx)%len(names)]
		base := buildValidFuzzAgent(name, bMode, bCmd, bVer, bSb, bFlags, bProf)
		ours := buildValidFuzzAgent(name, oMode, oCmd, oVer, oSb, oFlags, oProf)
		theirs := buildValidFuzzAgent(name, tMode, tCmd, tVer, tSb, tFlags, tProf)

		// Precondition check: generated inputs are valid.
		assertValidMergedAgent(t, "base", name, base)
		assertValidMergedAgent(t, "ours", name, ours)
		assertValidMergedAgent(t, "theirs", name, theirs)

		var rep MergeReport
		res, err := MergeAgents(
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: ours},
			map[string]agentspec.Agent{name: theirs},
			AgentsMergeOptions{},
			&rep,
		)
		if err != nil {
			t.Fatalf("MergeAgents failed: %v", err)
		}
		merged, ok := lookupForMerge(name, res.Agents)
		if !ok {
			t.Fatalf("merged agent %q missing from result", name)
		}

		// Killer Oracle (Carbon P0-4): valid inputs NEVER produce !Launchable,
		// invalid protocol, or !Confinable(base/profiles).
		assertValidMergedAgent(t, "merged", name, merged)

		// No hybrid synthesis when one side switched to endpoint-only from non-remote
		// while the other remained non-remote.
		if !base.IsRemoteACP() && !ours.IsRemoteACP() && theirs.IsRemoteACP() {
			if !merged.IsRemoteACP() || len(merged.Command) != 0 {
				t.Fatalf("Cases B/C synthesized hybrid: merged=%+v (ACP=%+v)", merged, merged.ACP)
			}
		}
		if !base.IsRemoteACP() && ours.IsRemoteACP() && !theirs.IsRemoteACP() {
			if !merged.IsRemoteACP() || len(merged.Command) != 0 {
				t.Fatalf("Case D synthesized hybrid: merged=%+v (ACP=%+v)", merged, merged.ACP)
			}
		}

		// Algebraic 3-way merge laws:
		// 1) Merge(b, b, t) ≈ t
		resBBT, err := MergeAgents(
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: theirs},
			AgentsMergeOptions{}, nil,
		)
		if err != nil {
			t.Fatalf("Merge(b,b,t): %v", err)
		}
		gotBBT, _ := lookupForMerge(name, resBBT.Agents)
		if !sameAgentModuloProfileOrder(name, gotBBT, theirs) {
			t.Fatalf("Merge(b,b,t) != t for %s:\nbase=%+v (ACP=%+v)\ntheirs=%+v (ACP=%+v)\ngot=%+v (ACP=%+v)", name, base, base.ACP, theirs, theirs.ACP, gotBBT, gotBBT.ACP)
		}

		// 2) Merge(b, o, b) ≈ o
		resBOB, err := MergeAgents(
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: ours},
			map[string]agentspec.Agent{name: base},
			AgentsMergeOptions{}, nil,
		)
		if err != nil {
			t.Fatalf("Merge(b,o,b): %v", err)
		}
		gotBOB, _ := lookupForMerge(name, resBOB.Agents)
		if !sameAgentModuloProfileOrder(name, gotBOB, ours) {
			t.Fatalf("Merge(b,o,b) != o for %s:\nbase=%+v (ACP=%+v)\nours=%+v (ACP=%+v)\ngot=%+v (ACP=%+v)", name, base, base.ACP, ours, ours.ACP, gotBOB, gotBOB.ACP)
		}

		// 3) Merge(b, x, x) ≈ x
		resBXX, err := MergeAgents(
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: ours},
			map[string]agentspec.Agent{name: ours},
			AgentsMergeOptions{}, nil,
		)
		if err != nil {
			t.Fatalf("Merge(b,x,x): %v", err)
		}
		gotBXX, _ := lookupForMerge(name, resBXX.Agents)
		if !sameAgentModuloProfileOrder(name, gotBXX, ours) {
			t.Fatalf("Merge(b,x,x) != x for %s:\nbase=%+v\nours=%+v\ngot=%+v", name, base, ours, gotBXX)
		}

		// 4) Idempotence: Merge(b, merged, merged) ≈ merged
		resIdem, err := MergeAgents(
			map[string]agentspec.Agent{name: base},
			map[string]agentspec.Agent{name: merged},
			map[string]agentspec.Agent{name: merged},
			AgentsMergeOptions{}, nil,
		)
		if err != nil {
			t.Fatalf("Merge(b,merged,merged): %v", err)
		}
		gotIdem, _ := lookupForMerge(name, resIdem.Agents)
		if !sameAgentModuloProfileOrder(name, gotIdem, merged) {
			t.Fatalf("idempotence failed for %s:\nmerged=%+v\ngot=%+v", name, merged, gotIdem)
		}
	})
}
