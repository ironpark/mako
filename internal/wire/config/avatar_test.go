package config

import (
	"slices"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func TestMergeAgentsKeepsAvatarsWhole(t *testing.T) {
	agents := func(agent, profile agentspec.Avatar) map[string]agentspec.Agent {
		return map[string]agentspec.Agent{"claude": {
			Command: []string{"claude"}, Avatar: agent,
			Profiles: []agentspec.Profile{{Name: "client", Avatar: profile}},
		}}
	}
	cat, blueCat := agentspec.Avatar{Bot: "cat"}, agentspec.Avatar{Bot: "cat", Color: "#1f7cf2"}
	picture := agentspec.Avatar{Picture: "aGk="}

	base := agents(agentspec.Avatar{}, cat)
	ours := agents(agentspec.Avatar{}, picture)
	theirs := agents(blueCat, blueCat)
	var rep MergeReport
	res, err := MergeAgents(base, ours, theirs, AgentsMergeOptions{}, &rep)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Agents
	if v := got["claude"].Avatar; v != blueCat {
		t.Errorf("the agent's avatar, which only they changed, is %+v", v)
	}
	if v := got["claude"].Profiles[0].Avatar; v != picture {
		t.Errorf("the profile's avatar, which both changed, is %+v, want ours whole", v)
	}
	if want := "agents.claude.profiles.client.avatar"; !slices.Contains(rep.Overrode, want) {
		t.Errorf("the report has %v, want %s", rep.Overrode, want)
	}
	if SameAgent("claude", base["claude"], ours["claude"]) {
		t.Error("agents that differ in a profile's avatar are the same")
	}
}
