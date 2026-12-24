package syncstate

import (
	"encoding/json"
	"strings"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func TestAvatarsAreSynced(t *testing.T) {
	huge := agentspec.Avatar{Picture: strings.Repeat("a", agentspec.MaxAvatarPicture+4)}
	a := agentspec.Agent{
		Command: agentspec.Builtin["claude"], Avatar: agentspec.Avatar{Bot: "brain"},
		Profiles: []agentspec.Profile{{Name: "client", Avatar: agentspec.Avatar{Picture: "aGk="}}, {Name: "big", Avatar: huge}},
	}
	data, err := MarshalAgent(a)
	if err != nil {
		t.Fatal(err)
	}
	var synced agentspec.Agent
	if err := json.Unmarshal(data, &synced); err != nil {
		t.Fatal(err)
	}
	got, conflict := ReconcileSyncedAgent("claude", synced, agentspec.Agent{Command: agentspec.Builtin["claude"]}, true)
	if conflict != nil {
		t.Fatalf("conflict: %+v", conflict)
	}
	if got.Avatar != a.Avatar || got.Profiles[0].Avatar != a.Profiles[0].Avatar {
		t.Errorf("synced %+v and %+v", got.Avatar, got.Profiles[0].Avatar)
	}
	if v := got.Profiles[1].Avatar; !v.IsZero() {
		t.Errorf("a picture over the limit was synced, %d bytes", len(v.Picture))
	}
	if IsDefaultAgent("claude", agentspec.Agent{Avatar: a.Avatar}) {
		t.Error("an agent with an avatar is untouched")
	}
}
