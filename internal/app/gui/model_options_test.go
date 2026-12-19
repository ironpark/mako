package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestEffortChoicesAcrossPickers(t *testing.T) {
	models := []*protocol.AgentModel{
		{Id: "other", Name: "alpha", Efforts: []string{"medium"}},
		{Id: "alpha", Name: "Alpha Pro", Efforts: []string{"low", "high"}},
		{Id: "beta", Name: "Beta Lite"},
		{Id: "gamma", Efforts: []string{"medium"}},
	}
	for _, id := range []string{"alpha", "Alpha Pro", "Alpha Pro (High)", "alpha-high", "Beta Lite"} {
		want := models[1].GetEfforts()
		if id == "Beta Lite" {
			want = nil
		}
		for _, got := range [][]string{effortChoices(models, id, nil), launchEffortChoices(models, id, "", launchModeNative), launchEffortChoices(models, id, "", agentspec.ProtocolACP)} {
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %v, want %v", id, got, want)
			}
		}
	}
	if got := launchEffortChoices(models, "missing", "", agentspec.ProtocolACP); len(got) != 0 {
		t.Fatalf("unknown ACP model inherited %v", got)
	}
}
