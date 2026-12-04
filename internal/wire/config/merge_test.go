package config

import (
	"errors"
	"path/filepath"
	"slices"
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
	var conflictErr *ProfileRenameConflictError
	if !errors.As(err, &conflictErr) {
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
