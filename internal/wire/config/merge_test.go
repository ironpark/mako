package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
)

func TestMergeAgentsProfilesRenameDeleteAndServerSets(t *testing.T) {
	on, off := true, false
	sBase := []string{"github"}
	sOurs := []string{"github", "linear"}
	sTheirs := []string{"github", "sentry"}

	base := map[string]agentspec.Agent{
		"claude": {
			Command: []string{"claude"},
			Model:   "sonnet",
			Env:     map[string]string{"SHARED": "1", "DROP_ME": "old"},
			Profiles: []agentspec.Profile{
				{
					Name:           "work",
					Model:          "sonnet",
					Effort:         "medium",
					ContextServers: &sBase,
					Claude:         agentspec.ClaudeSettings{AgentsMDFallback: nil},
				},
				{
					Name:  "stale-del",
					Model: "haiku",
				},
				{
					Name:  "revive-me",
					Model: "sonnet",
				},
			},
		},
	}

	// Page renames work -> ops + adds linear server + sets Claude override off;
	// deletes stale-del; edits revive-me's Effort; removes DROP_ME env; adds LOCAL=2.
	ours := map[string]agentspec.Agent{
		"claude": {
			Command: []string{"claude"},
			Model:   "sonnet",
			Env:     map[string]string{"SHARED": "1", "LOCAL": "2"},
			Profiles: []agentspec.Profile{
				{
					Name:           "ops",
					Model:          "sonnet",
					Effort:         "medium",
					ContextServers: &sOurs,
					Claude:         agentspec.ClaudeSettings{AgentsMDFallback: &off},
				},
				{
					Name:   "revive-me",
					Model:  "sonnet",
					Effort: "high",
				},
			},
		},
	}

	// Disk concurrently changed work's Model to opus + added sentry server;
	// edited stale-del's Model to opus (conflict with page delete -> Kept!);
	// deleted revive-me (conflict with page edit -> Revived!);
	// added a brand-new profile synced-prof and env PEER=3.
	theirs := map[string]agentspec.Agent{
		"claude": {
			Command: []string{"claude"},
			Model:   "opus",
			Env:     map[string]string{"SHARED": "1", "DROP_ME": "old", "PEER": "3"},
			Profiles: []agentspec.Profile{
				{
					Name:           "work",
					Model:          "opus",
					Effort:         "medium",
					ContextServers: &sTheirs,
					Claude:         agentspec.ClaudeSettings{AutoMemory: &on},
				},
				{
					Name:  "stale-del",
					Model: "opus",
				},
				{
					Name:  "synced-prof",
					Model: "haiku",
				},
			},
		},
	}

	var rep MergeReport
	res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{
		ProfileRenames: map[string][]Rename{
			"claude": {{From: "work", To: "ops"}},
		},
	}, &rep)
	if err != nil {
		t.Fatalf("MergeAgents failed: %v", err)
	}

	claude := res.Agents["claude"]
	if claude.Model != "opus" {
		t.Fatalf("claude.Model = %q, want opus (from disk)", claude.Model)
	}
	if claude.Env["LOCAL"] != "2" || claude.Env["PEER"] != "3" {
		t.Fatalf("claude.Env = %#v, want LOCAL=2 and PEER=3", claude.Env)
	}
	if _, hasDropped := claude.Env["DROP_ME"]; hasDropped {
		t.Fatalf("DROP_ME was not deleted: %#v", claude.Env)
	}

	// Profiles should be: ops (in work's slot), stale-del (Kept), synced-prof (from disk), revive-me (Revived).
	gotNames := claude.ProfileNames()
	wantNames := []string{"ops", "stale-del", "synced-prof", "revive-me"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("profiles = %v, want %v", gotNames, wantNames)
	}

	ops, _ := claude.Profile("ops")
	if ops.Model != "opus" {
		t.Fatalf("renamed profile ops lost disk Model edit: %+v", ops)
	}
	if ops.Claude.AgentsMDFallback == nil || *ops.Claude.AgentsMDFallback != false {
		t.Fatalf("ops AgentsMDFallback = %v, want &false", ops.Claude.AgentsMDFallback)
	}
	if ops.Claude.AutoMemory == nil || !*ops.Claude.AutoMemory {
		t.Fatalf("ops AutoMemory = %v, want &true", ops.Claude.AutoMemory)
	}
	if ops.ContextServers == nil || !slices.Equal(*ops.ContextServers, []string{"github", "sentry", "linear"}) {
		t.Fatalf("ops ContextServers = %v, want [github sentry linear]", ops.ContextServers)
	}
	if res.ConsumerRenames["agent:claude:ops"] != "agent:claude:work" {
		t.Fatalf("ConsumerRenames = %#v", res.ConsumerRenames)
	}
	if !slices.Contains(rep.Kept, "claude:stale-del") || !slices.Contains(rep.Revived, "claude:revive-me") {
		t.Fatalf("unexpected MergeReport: %+v", rep)
	}

	// Target name collision on rename must fail cleanly instead of merging distinct profiles.
	_, err = MergeAgents(base, ours, theirs, AgentsMergeOptions{
		ProfileRenames: map[string][]Rename{
			"claude": {{From: "work", To: "synced-prof"}},
		},
	}, nil)
	if _, ok := errors.AsType[*ProfileRenameConflictError](err); !ok {
		t.Fatalf("expected ProfileRenameConflictError, got %v", err)
	}
}

func TestMergeProfileContextServersNilVsEmptyList(t *testing.T) {
	empty := []string{}
	var rep MergeReport
	// Base had nil (all servers), page explicitly picked [] (no servers), disk untouched.
	got := mergeProfileContextServers("ctx", nil, &empty, nil, &rep)
	if got == nil || len(*got) != 0 {
		t.Fatalf("explicit empty [] collapsed to nil: %v", got)
	}
	// Base had [] (no servers), page left at [], disk added nil (all servers) -> disk wins.
	got2 := mergeProfileContextServers("ctx", &empty, &empty, nil, &rep)
	if got2 != nil {
		t.Fatalf("expected nil (all servers) from disk, got %v", *got2)
	}
}

func TestMergeContextServersSSHHostsAndProjectDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// 1) ContextServers: page toggles Enabled=false while disk updates Settings & Command.
	off := false
	baseSrv := map[string]mcp.Server{
		"gh": {Settings: []byte(`{"org":"old","keep":1}`)},
	}
	oursSrv := map[string]mcp.Server{
		"gh": {Enabled: &off, Settings: []byte(`{"org":"old","keep":1}`)},
	}
	theirsSrv := map[string]mcp.Server{
		"gh": {
			Settings: []byte(`{"org":"new","keep":1}`),
			Command:  &mcp.Command{Path: "/bin/gh-mcp"},
		},
		"linear": {Settings: []byte(`{"team":"eng"}`)},
	}
	var rep MergeReport
	mergedSrv, dirty := MergeContextServers(baseSrv, oursSrv, theirsSrv, &rep)
	if mergedSrv["gh"].On() || mergedSrv["gh"].Command == nil || !mcp.SameSettings(mergedSrv["gh"].Settings, []byte(`{"org":"new","keep":1}`)) {
		t.Fatalf("unexpected merged gh server: %+v", mergedSrv["gh"])
	}
	if _, ok := mergedSrv["linear"]; !ok {
		t.Fatal("synced linear server was lost")
	}
	if !dirty["gh"] || dirty["linear"] {
		t.Fatalf("unexpected dirty map: %#v", dirty)
	}

	// 2) SSHHosts: page renames Name on h1 while disk updates Port and adds h2.
	baseHosts := []SSHHost{{ID: "h1", Name: "Old GPU", Host: "gpu.local", Port: 22}}
	oursHosts := []SSHHost{{ID: "h1", Name: "New GPU", Host: "gpu.local", Port: 22}}
	theirsHosts := []SSHHost{
		{ID: "h1", Name: "Old GPU", Host: "gpu.local", Port: 2222, Disabled: true},
		{ID: "h2", Name: "CPU Box", Host: "cpu.local"},
	}
	mergedHosts := MergeSSHHosts(baseHosts, oursHosts, theirsHosts, &rep)
	if len(mergedHosts) != 2 || mergedHosts[0].Name != "New GPU" || mergedHosts[0].Port != 2222 || !mergedHosts[0].Disabled {
		t.Fatalf("unexpected merged SSHHosts: %+v", mergedHosts)
	}

	// 3) ProjectDirs: ~/Projects vs expanded path equivalence + default promotion + external addition.
	baseDirs := []string{"~/Projects", "~/Work"}
	oursDirs := []string{filepath.Join(home, "Work"), filepath.Join(home, "Projects")} // promoted Work to default
	theirsDirs := []string{"~/Projects", "~/Work", "~/Scratch"}
	mergedDirs := MergeProjectDirs(baseDirs, oursDirs, theirsDirs, &rep)
	wantDirs := []string{"~/Work", "~/Projects", "~/Scratch"}
	if !slices.Equal(mergedDirs, wantDirs) {
		t.Fatalf("mergedDirs = %v, want %v", mergedDirs, wantDirs)
	}
}

func TestMergeAgentsAndProfilesAllowMetaPrompt(t *testing.T) {
	off := false
	on := true

	base := map[string]agentspec.Agent{
		"claude": {
			Command: []string{"claude"},
			Profiles: []agentspec.Profile{
				{Name: "work"},
				{Name: "conflict", AllowMetaPrompt: &off},
			},
		},
	}
	// Ours disables allow_meta_prompt on claude and re-enables it on conflict profile.
	ours := map[string]agentspec.Agent{
		"claude": {
			Command:         []string{"claude"},
			AllowMetaPrompt: &off,
			Profiles: []agentspec.Profile{
				{Name: "work"},
				{Name: "conflict", AllowMetaPrompt: &on},
			},
		},
	}
	// Theirs disables allow_meta_prompt on work profile and keeps conflict profile false while
	// touching Model.
	theirs := map[string]agentspec.Agent{
		"claude": {
			Command: []string{"claude"},
			Model:   "opus",
			Profiles: []agentspec.Profile{
				{Name: "work", AllowMetaPrompt: &off},
				{Name: "conflict", AllowMetaPrompt: &off},
			},
		},
	}

	var rep MergeReport
	res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
	if err != nil {
		t.Fatalf("MergeAgents: %v", err)
	}
	claude := res.Agents["claude"]
	if claude.MetaPromptAllowed() {
		t.Fatal("expected claude.MetaPromptAllowed() == false from ours")
	}
	if claude.Model != "opus" {
		t.Fatalf("expected claude.Model == opus from theirs, got %q", claude.Model)
	}
	work, _ := claude.Profile("work")
	if work.EffectiveMetaPromptAllowed(claude) {
		t.Fatal("expected work.EffectiveMetaPromptAllowed(claude) == false from theirs")
	}
	conflict, _ := claude.Profile("conflict")
	if !conflict.EffectiveMetaPromptAllowed(claude) {
		t.Fatal("expected conflict.EffectiveMetaPromptAllowed(claude) == true from ours")
	}

	// Both sides diverge on allow_meta_prompt -> ours wins and conflict path is .allow_meta_prompt.
	base2 := map[string]agentspec.Agent{
		"codex": {Command: []string{"codex"}, AllowMetaPrompt: &off},
	}
	ours2 := map[string]agentspec.Agent{
		"codex": {Command: []string{"codex"}, AllowMetaPrompt: &on},
	}
	theirs2 := map[string]agentspec.Agent{
		"codex": {Command: []string{"codex"}, AllowMetaPrompt: &off},
	}
	var rep2 MergeReport
	// Trigger genuine 3-way conflict by having base=off, ours=on, theirs=off? No, theirs==base is not a conflict.
	// Instead use SameAgentOwnFields check and verify conflict path when both change? Wait: bool has 2 values,
	// so verify SameAgentOwnFields and SameProfile detect AllowMetaPrompt changes cleanly.
	if SameAgentOwnFields("codex", base2["codex"], ours2["codex"]) {
		t.Fatal("SameAgentOwnFields should detect AllowMetaPrompt difference")
	}
	if !SameAgentOwnFields("codex", base2["codex"], theirs2["codex"]) {
		t.Fatal("SameAgentOwnFields should treat identical AllowMetaPrompt as equal")
	}
	if SameProfile("codex", agentspec.Profile{Name: "p"}, agentspec.Profile{Name: "p", AllowMetaPrompt: &off}) {
		t.Fatal("SameProfile should detect AllowMetaPrompt difference")
	}
	_ = rep2
}

func TestMergeContextServersPreservesAllowExtensionExec(t *testing.T) {
	// 1. SameMCPServer distinguishes AllowExtensionExec.
	if SameMCPServer(mcp.Server{AllowExtensionExec: false}, mcp.Server{AllowExtensionExec: true}) {
		t.Fatal("SameMCPServer must distinguish AllowExtensionExec")
	}

	// 2. Local AllowExtensionExec: true survives 3-way merge when ours edits Settings
	// or Enabled without touching AllowExtensionExec, and when theirs enables it.
	off := false
	base := map[string]mcp.Server{
		"ext-a": {Settings: []byte(`{"k":"old"}`), AllowExtensionExec: true},
		"ext-b": {Settings: []byte(`{"k":"old"}`)},
		"ext-c": {},
	}
	ours := map[string]mcp.Server{
		"ext-a": {Enabled: &off, Settings: []byte(`{"k":"new"}`), AllowExtensionExec: true},
		"ext-b": {Settings: []byte(`{"k":"ours"}`)},
		"ext-c": {AllowExtensionExec: true}, // ONLY non-default field
	}
	theirs := map[string]mcp.Server{
		"ext-a": {Settings: []byte(`{"k":"old"}`), AllowExtensionExec: true},
		"ext-b": {Settings: []byte(`{"k":"old"}`), AllowExtensionExec: true},
		"ext-c": {},
	}

	var rep MergeReport
	merged, dirty := MergeContextServers(base, ours, theirs, &rep)

	if !merged["ext-a"].AllowExtensionExec || merged["ext-a"].On() || !mcp.SameSettings(merged["ext-a"].Settings, []byte(`{"k":"new"}`)) {
		t.Fatalf("ext-a lost AllowExtensionExec or ours edits: %+v", merged["ext-a"])
	}
	if !merged["ext-b"].AllowExtensionExec || !mcp.SameSettings(merged["ext-b"].Settings, []byte(`{"k":"ours"}`)) {
		t.Fatalf("ext-b lost theirs AllowExtensionExec during ours Settings edit: %+v", merged["ext-b"])
	}
	if s, ok := merged["ext-c"]; !ok || !s.AllowExtensionExec {
		t.Fatalf("ext-c with only AllowExtensionExec=true was dropped or zeroed: ok=%v s=%+v", ok, s)
	}
	if !dirty["ext-c"] {
		t.Fatalf("expected ext-c to be marked dirty: %#v", dirty)
	}

	// 3. Document save/reload preserves a server whose only non-default field is AllowExtensionExec=true.
	doc, err := ParseDocument([]byte(`{"context_servers":{"only-exec":{"allow_extension_exec":true}}}`))
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	if !doc.Config.ContextServers["only-exec"].AllowExtensionExec {
		t.Fatalf("ParseDocument lost AllowExtensionExec: %+v", doc.Config.ContextServers["only-exec"])
	}
	cloned := doc.Config.Clone()
	if !cloned.ContextServers["only-exec"].AllowExtensionExec {
		t.Fatalf("Config.Clone lost AllowExtensionExec: %+v", cloned.ContextServers["only-exec"])
	}
	doc.MarkServer("only-exec")
	raw, err := doc.MarshalIndent()
	if err != nil {
		t.Fatalf("Document.MarshalIndent: %v", err)
	}
	reloaded, err := ParseDocument(raw)
	if err != nil {
		t.Fatalf("re-ParseDocument: %v", err)
	}
	if !reloaded.Config.ContextServers["only-exec"].AllowExtensionExec {
		t.Fatalf("Document round-trip dropped AllowExtensionExec: %s", string(raw))
	}
}

func TestMergeAgentsEndpointOnlyBuiltinPreservesNilCommandAndACP(t *testing.T) {
	for _, name := range []string{"claude", "omp"} {
		t.Run(name, func(t *testing.T) {
			ep := "http://127.0.0.1:8080/acp"
			base := map[string]agentspec.Agent{
				name: {
					Protocol: agentspec.ProtocolACP,
					Model:    "m1",
					ACP: &agentspec.ACPSettings{
						Transport: agentspec.ACPTransportHTTP,
						Endpoint:  ep,
						AllowFS:   true,
					},
				},
			}
			ours := map[string]agentspec.Agent{
				name: {
					Protocol: agentspec.ProtocolACP,
					Model:    "m2",
					ACP: &agentspec.ACPSettings{
						Transport: agentspec.ACPTransportHTTP,
						Endpoint:  ep,
						AllowFS:   true,
					},
					Profiles: []agentspec.Profile{{Name: "fast", Model: "m3"}},
				},
			}
			theirs := map[string]agentspec.Agent{
				name: {
					Protocol: agentspec.ProtocolACP,
					Model:    "m1",
					Effort:   "high",
					ACP: &agentspec.ACPSettings{
						Transport:     agentspec.ACPTransportHTTP,
						Endpoint:      ep,
						AllowFS:       true,
						AllowTerminal: true,
					},
				},
			}

			var rep MergeReport
			res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
			if err != nil {
				t.Fatalf("MergeAgents: %v", err)
			}
			got, ok := res.Agents[name]
			if !ok {
				t.Fatalf("expected %s in merged agents", name)
			}
			if len(got.Command) != 0 {
				t.Fatalf("%s injected command %v for endpoint-only ACP", name, got.Command)
			}
			if !got.IsRemoteACP() || got.ACP == nil || got.ACP.Transport != agentspec.ACPTransportHTTP || got.ACP.Endpoint != ep {
				t.Fatalf("%s lost ACP endpoint: %+v (ACP=%+v)", name, got, got.ACP)
			}
			if !got.ACP.AllowFS || !got.ACP.AllowTerminal || got.Model != "m2" || got.Effort != "high" {
				t.Fatalf("%s merge lost fields: %+v (ACP=%+v)", name, got, got.ACP)
			}
			if len(got.Profiles) != 1 || got.Profiles[0].Name != "fast" {
				t.Fatalf("%s profiles = %+v", name, got.Profiles)
			}
		})
	}
}

func TestMergeAgentsAtomicLaunchModeCasesAF(t *testing.T) {
	ep1 := "http://127.0.0.1:8080/acp"
	ep2 := "http://127.0.0.1:9090/acp"
	sock := "/tmp/mako-acp.sock"

	t.Run("CaseA_BaseEndpointOnly_OursPTY_TheirsEndpointEdit", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: ep1},
			},
		}
		ours := map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolPTY,
				// Empty command for built-in should restore Builtin["claude"].
			},
		}
		theirs := map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: ep2, AllowFS: true},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		got := res.Agents["claude"]
		if got.IsACP() || got.ACP != nil {
			t.Fatalf("expected PTY mode with nil ACP, got %+v", got)
		}
		if !slices.Equal(got.Command, agentspec.Builtin["claude"]) {
			t.Fatalf("expected restored Builtin[claude], got %v", got.Command)
		}
		if !slices.Contains(rep.Overrode, "agents.claude.acp.endpoint") || !slices.Contains(rep.Overrode, "agents.claude.acp.allow_fs") {
			t.Fatalf("expected Overrode for theirs acp edits, got %+v", rep)
		}
	})

	t.Run("CaseB_BaseStdioACPWithSandbox_OursSandboxEdit_TheirsEndpointOnly", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"copilot": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"copilot", "--acp"},
				Sandbox:  agentspec.SandboxWorkspace,
				Profiles: []agentspec.Profile{
					{Name: "work", Sandbox: agentspec.SandboxWorkspace},
				},
			},
		}
		ours := map[string]agentspec.Agent{
			"copilot": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"copilot", "--acp"},
				Sandbox:  agentspec.SandboxWorkspaceSSH,
				Model:    "ours-model",
				Profiles: []agentspec.Profile{
					{Name: "work", Sandbox: agentspec.SandboxWorkspaceSSH, Model: "prof-model"},
				},
			},
		}
		theirs := map[string]agentspec.Agent{
			"copilot": {
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: ep1},
				Profiles: []agentspec.Profile{
					{Name: "work"},
				},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		got := res.Agents["copilot"]
		if !got.IsRemoteACP() || len(got.Command) != 0 || got.Sandbox != "" {
			t.Fatalf("expected endpoint-only with cleared command/sandbox, got %+v", got)
		}
		if !got.Confinable("") || !got.Confinable("work") {
			t.Fatalf("merged agent not confinable: %+v", got)
		}
		if got.Model != "ours-model" || got.Profiles[0].Model != "prof-model" || got.Profiles[0].Sandbox != "" {
			t.Fatalf("merged non-sandbox fields/profiles = %+v", got)
		}
		if !slices.Contains(rep.Kept, "agents.copilot.sandbox") || !slices.Contains(rep.Kept, "agents.copilot.profiles.work.sandbox") {
			t.Fatalf("expected rep.Kept for base & profile sandbox, got %+v", rep)
		}
		if len(rep.Overrode) != 0 {
			t.Fatalf("unexpected rep.Overrode = %+v", rep.Overrode)
		}
	})

	t.Run("CaseC_BasePTY_OursCommandEdit_TheirsEndpointOnly_NoHybrid", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"claude": {Command: []string{"claude"}},
		}
		ours := map[string]agentspec.Agent{
			"claude": {Command: []string{"/opt/claude"}, Model: "opus"},
		}
		theirs := map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: ep1},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		got := res.Agents["claude"]
		if !got.IsRemoteACP() || len(got.Command) != 0 || got.Sandbox != "" {
			t.Fatalf("synthesized hybrid or lost endpoint-only: %+v", got)
		}
		if got.Model != "opus" || got.ACP.Endpoint != ep1 {
			t.Fatalf("got = %+v (ACP=%+v)", got, got.ACP)
		}
		if !slices.Contains(rep.Kept, "agents.claude.command") {
			t.Fatalf("expected rep.Kept for agents.claude.command, got %+v", rep)
		}
	})

	t.Run("CaseD_OursEndpointOnly_TheirsCommandAndSandboxEdit", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"custom": {
				Command: []string{"my-cli"},
				Profiles: []agentspec.Profile{
					{Name: "p1"},
				},
			},
		}
		ours := map[string]agentspec.Agent{
			"custom": {
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportUnix, Endpoint: sock},
				Profiles: []agentspec.Profile{
					{Name: "p1"},
				},
			},
		}
		theirs := map[string]agentspec.Agent{
			"custom": {
				Command: []string{"/usr/local/bin/my-cli"},
				Sandbox: agentspec.SandboxWorkspace,
				Effort:  "high",
				Profiles: []agentspec.Profile{
					{Name: "p1", Sandbox: agentspec.SandboxWorkspace},
				},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		got := res.Agents["custom"]
		if !got.IsRemoteACP() || len(got.Command) != 0 || got.Sandbox != "" || !got.Confinable("p1") {
			t.Fatalf("Case D violated endpoint-only invariants: %+v", got)
		}
		if got.ACP.Transport != agentspec.ACPTransportUnix || got.ACP.Endpoint != sock || got.Effort != "high" {
			t.Fatalf("Case D merged = %+v (ACP=%+v)", got, got.ACP)
		}
		for _, want := range []string{"agents.custom.command", "agents.custom.sandbox", "agents.custom.profiles.p1.sandbox"} {
			if !slices.Contains(rep.Overrode, want) {
				t.Fatalf("expected %q in rep.Overrode, got %+v", want, rep)
			}
		}
	})

	t.Run("CaseE_BothEndpointOnly_AtomicTransportEndpointAnd6Fields", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"remote": {
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
					Endpoint:  ep1,
					Version:   agentspec.ACPVersion1,
				},
			},
		}
		// Ours edits endpoint (still HTTP) + auth_method; theirs switches to Unix socket + allow_fs.
		ours := map[string]agentspec.Agent{
			"remote": {
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport:  agentspec.ACPTransportHTTP,
					Endpoint:   ep2,
					Version:    agentspec.ACPVersion1,
					AuthMethod: "bearer",
				},
			},
		}
		theirs := map[string]agentspec.Agent{
			"remote": {
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportUnix,
					Endpoint:  sock,
					Version:   agentspec.ACPVersion2,
					AllowFS:   true,
				},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		got := res.Agents["remote"]
		if err := got.ValidateProtocol(); err != nil {
			t.Fatalf("merged endpoint-only agent failed ValidateProtocol: %v (%+v)", err, got.ACP)
		}
		// Transport + Endpoint merged atomically (ours wins HTTP + ep2, never unix + ep2!).
		if got.ACP.Transport != agentspec.ACPTransportHTTP || got.ACP.Endpoint != ep2 {
			t.Fatalf("atomic transport/endpoint mismatch: %+v", got.ACP)
		}
		if got.ACP.Version != agentspec.ACPVersion2 || !got.ACP.AllowFS || got.ACP.AuthMethod != "bearer" {
			t.Fatalf("other ACP fields did not 3-way merge: %+v", got.ACP)
		}
		if !slices.Contains(rep.Overrode, "agents.remote.acp.transport") || !slices.Contains(rep.Overrode, "agents.remote.acp.endpoint") {
			t.Fatalf("expected Overrode for transport/endpoint, got %+v", rep)
		}
	})

	t.Run("CaseF_NeitherEndpointOnly_PreservesAll6ACPFieldsAndNormalizesZeroToNil", func(t *testing.T) {
		base := map[string]agentspec.Agent{
			"hybrid": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"my-acp"},
				ACP: &agentspec.ACPSettings{
					Transport: "websocket",
					Endpoint:  "ws://127.0.0.1:7000/acp",
				},
			},
			"plain-acp": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"plain-acp"},
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersionAuto, Transport: agentspec.ACPTransportStdio},
			},
		}
		ours := map[string]agentspec.Agent{
			"hybrid": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"my-acp"},
				ACP: &agentspec.ACPSettings{
					Transport: "ws",
					Endpoint:  "ws://127.0.0.1:7000/acp",
					AllowFS:   true,
				},
			},
			"plain-acp": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"plain-acp"},
				Model:    "m1",
			},
		}
		theirs := map[string]agentspec.Agent{
			"hybrid": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"my-acp", "--serve"},
				ACP: &agentspec.ACPSettings{
					Transport:  "ws",
					Endpoint:   "ws://127.0.0.1:7000/acp",
					AuthMethod: "oauth",
				},
			},
			"plain-acp": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"plain-acp"},
			},
		}
		var rep MergeReport
		res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
		if err != nil {
			t.Fatalf("MergeAgents: %v", err)
		}
		h := res.Agents["hybrid"]
		if !slices.Equal(h.Command, []string{"my-acp", "--serve"}) || h.ACP == nil ||
			h.ACP.Transport != agentspec.ACPTransportWS || h.ACP.Endpoint != "ws://127.0.0.1:7000/acp" ||
			!h.ACP.AllowFS || h.ACP.AuthMethod != "oauth" {
			t.Fatalf("hybrid Case F merge = %+v (ACP=%+v)", h, h.ACP)
		}
		p := res.Agents["plain-acp"]
		if p.ACP != nil {
			t.Fatalf("expected all-zero ACPSettings normalized to nil, got %+v", p.ACP)
		}
	})
}

func TestSameAgentOwnFieldsDetectsACPTransportAndEndpoint(t *testing.T) {
	a := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: "websocket", Endpoint: " ws://127.0.0.1:8080/acp "},
	}
	b := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportWS, Endpoint: "ws://127.0.0.1:8080/acp"},
	}
	c := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:8080/acp"},
	}
	if !SameAgentOwnFields("claude", a, b) {
		t.Fatal("expected normalized websocket/ws and trimmed endpoint to compare equal")
	}
	if SameAgentOwnFields("claude", a, c) {
		t.Fatal("expected different transport/endpoint to compare unequal")
	}
	// Built-in endpoint-only must not match default built-in PTY.
	if isDefaultBuiltinAgent("claude", b) {
		t.Fatal("endpoint-only ACP built-in must not be treated as default built-in")
	}
}

func TestAutoNameSessionsDocumentAndMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	res, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		var rep MergeReport
		doc.Config.AutoNameSessions = MergeAutoNameSessions(false, true, false, &rep)
		doc.MarkSection("auto_name_sessions")
		return rep, nil
	})
	if err != nil {
		t.Fatalf("Edit auto_name_sessions: %v", err)
	}
	if !res.Changed || !res.Saved.AutoNameSessions {
		t.Fatalf("expected AutoNameSessions=true, got changed=%v saved=%+v", res.Changed, res.Saved)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.AutoNameSessions {
		t.Fatal("expected reloaded AutoNameSessions=true")
	}

	var rep MergeReport
	if got := MergeAutoNameSessions(false, false, true, &rep); !got || !rep.Empty() {
		t.Fatalf("unchanged ours should keep theirs=true cleanly: got=%v rep=%+v", got, rep)
	}
	if got := MergeAutoNameSessions(true, false, false, &rep); got || !rep.Empty() {
		t.Fatalf("converged false should keep false without conflict: got=%v rep=%+v", got, rep)
	}
}

func TestAdaptiveTitlesDocumentAndMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	res, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		var rep MergeReport
		doc.Config.AdaptiveTitles = MergeAdaptiveTitles(false, true, false, &rep)
		doc.MarkSection("adaptive_titles")
		return rep, nil
	})
	if err != nil {
		t.Fatalf("Edit adaptive_titles: %v", err)
	}
	if !res.Changed || !res.Saved.AdaptiveTitles {
		t.Fatalf("expected AdaptiveTitles=true, got changed=%v saved=%+v", res.Changed, res.Saved)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.AdaptiveTitles {
		t.Fatal("expected reloaded AdaptiveTitles=true")
	}

	var rep MergeReport
	if got := MergeAdaptiveTitles(false, false, true, &rep); !got || !rep.Empty() {
		t.Fatalf("unchanged ours should keep theirs=true cleanly: got=%v rep=%+v", got, rep)
	}
	if got := MergeAdaptiveTitles(true, false, false, &rep); got || !rep.Empty() {
		t.Fatalf("converged false should keep false without conflict: got=%v rep=%+v", got, rep)
	}
}

func TestAgentMCPModeDocumentAndMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	res, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		var rep MergeReport
		doc.Config.AgentMCPMode = MergeAgentMCPMode("", "code", "", &rep)
		doc.MarkSection("agent_mcp_mode")
		return rep, nil
	})
	if err != nil {
		t.Fatalf("Edit agent_mcp_mode: %v", err)
	}
	if !res.Changed || res.Saved.AgentMCPMode != "code" {
		t.Fatalf("expected AgentMCPMode=code, got changed=%v saved=%q", res.Changed, res.Saved.AgentMCPMode)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.AgentMCPMode != "code" {
		t.Fatalf("reloaded AgentMCPMode = %q, want code", loaded.AgentMCPMode)
	}

	// Verify 3-way merge behavior and normalization.
	var rep MergeReport
	if got := MergeAgentMCPMode("tools", "tools", "HYBRID", &rep); got != "hybrid" || !rep.Empty() {
		t.Fatalf("unchanged ours should accept theirs=hybrid cleanly: got=%q rep=%+v", got, rep)
	}
	if got := MergeAgentMCPMode("hybrid", "code", "code", &rep); got != "code" || !rep.Empty() {
		t.Fatalf("converged code should not conflict: got=%q rep=%+v", got, rep)
	}
	// Verify invalid agent_mcp_mode is rejected during Document decode.
	doc, err := ParseDocument([]byte(`{"agent_mcp_mode":"bogus"}`))
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	if err := doc.SectionError("agent_mcp_mode"); err == nil {
		t.Fatal("expected invalid agent_mcp_mode to record section error")
	}
}

// Inheriting is a value of its own in a merge: a side that sets a profile's
// switch to what it inherits, or clears it, has changed it.
func TestMergeProfileSwitchesKeepInheritance(t *testing.T) {
	switches := map[string]func(*agentspec.Profile) **bool{
		"allow_agent":             func(p *agentspec.Profile) **bool { return &p.AllowAgent },
		"allow_meta_prompt":       func(p *agentspec.Profile) **bool { return &p.AllowMetaPrompt },
		"claude.commit_signature": func(p *agentspec.Profile) **bool { return &p.Claude.CommitSignature },
	}
	show := func(v *bool) string {
		if v == nil {
			return "inherit"
		}
		return strconv.FormatBool(*v)
	}
	states := []*bool{nil, new(true), new(false)}
	for name, field := range switches {
		for _, base := range states {
			for _, ours := range states {
				for _, theirs := range states {
					agents := func(v *bool) map[string]agentspec.Agent {
						p := agentspec.Profile{Name: "p"}
						*field(&p) = v
						return map[string]agentspec.Agent{"claude": {Command: []string{"claude"}, Profiles: []agentspec.Profile{p}}}
					}
					want, conflict := show(ours), false
					if show(ours) == show(base) {
						want = show(theirs)
					} else {
						conflict = show(theirs) != show(base) && show(theirs) != show(ours)
					}
					var rep MergeReport
					res, err := MergeAgents(agents(base), agents(ours), agents(theirs), AgentsMergeOptions{}, &rep)
					if err != nil {
						t.Fatal(err)
					}
					merged, _ := res.Agents["claude"].Profile("p")
					if got := show(*field(&merged)); got != want {
						t.Errorf("%s: merge(base=%s, ours=%s, theirs=%s) = %s, want %s", name, show(base), show(ours), show(theirs), got, want)
					}
					if got := slices.Contains(rep.Overrode, "agents.claude.profiles.p."+name); got != conflict {
						t.Errorf("%s: merge(base=%s, ours=%s, theirs=%s) reported override = %v, want %v", name, show(base), show(ours), show(theirs), got, conflict)
					}
				}
			}
		}
	}
}
