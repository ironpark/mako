package config

import (
	"errors"
	"slices"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func claudeWith(profiles ...agentspec.Profile) map[string]agentspec.Agent {
	return map[string]agentspec.Agent{"claude": {Command: []string{"claude"}, Profiles: profiles}}
}

// A profile takes the name of one deleted on the same page, unless that one
// was edited on disk meanwhile.
func TestMergeProfileRenamedOntoADeletedOne(t *testing.T) {
	base := claudeWith(agentspec.Profile{Name: "fast", Model: "a"}, agentspec.Profile{Name: "fast2", Model: "b"})
	ours := claudeWith(agentspec.Profile{Name: "fast", Model: "b"})
	opts := AgentsMergeOptions{ProfileRenames: map[string][]Rename{"claude": {{From: "fast2", To: "fast"}}}}

	res, err := MergeAgents(base, ours, base, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Agents["claude"].Profiles; len(got) != 1 || got[0].Name != "fast" || got[0].Model != "b" {
		t.Fatalf("profiles %+v; want fast2's alone, as fast", got)
	}
	if got := res.ConsumerRenames["agent:claude:fast"]; got != "agent:claude:fast2" {
		t.Errorf("the profile's secrets are taken from %q", got)
	}

	// What the disk changed of the renamed profile stays in it.
	theirs := claudeWith(agentspec.Profile{Name: "fast", Model: "a"}, agentspec.Profile{Name: "fast2", Model: "b", Effort: "high"})
	if res, err = MergeAgents(base, ours, theirs, opts, nil); err != nil {
		t.Fatal(err)
	}
	if got := res.Agents["claude"].Profiles; len(got) != 1 || got[0].Model != "b" || got[0].Effort != "high" {
		t.Fatalf("profiles %+v; want the disk's effort kept", got)
	}

	theirs = claudeWith(agentspec.Profile{Name: "fast", Model: "edited"}, agentspec.Profile{Name: "fast2", Model: "b"})
	if _, err := MergeAgents(base, ours, theirs, opts, nil); err == nil {
		t.Fatal("a profile edited on disk was dropped for another's name")
	} else if _, ok := errors.AsType[*ProfileRenameConflictError](err); !ok {
		t.Fatal(err)
	}
}

// FuzzMergeProfilesUntouchedDisk: whatever a page deletes, renames and adds,
// and in whatever order names are given up and taken, saving it over a disk
// nobody changed gives the page's profiles.
func FuzzMergeProfilesUntouchedDisk(f *testing.F) {
	names := []string{"p0", "p1", "p2", "p3", "p4"}
	models := []string{"m0", "m1", "m2"}
	f.Add([]byte{0, 0, 0, 1, 1, 0})          // delete p0, rename p1 to p0
	f.Add([]byte{1, 0, 3, 2, 0, 0})          // rename p0 to p3, add p0 as it was
	f.Add([]byte{1, 0, 3, 1, 1, 0, 1, 3, 1}) // swap p0 and p1
	f.Fuzz(func(t *testing.T, ops []byte) {
		type edited struct {
			agentspec.Profile
			from string // its name in base, "" for one added
		}
		var base []agentspec.Profile
		var page []edited
		for i := range 3 {
			p := agentspec.Profile{Name: names[i], Model: models[i]}
			base = append(base, p)
			page = append(page, edited{p, p.Name})
		}
		at := func(name string) int {
			return slices.IndexFunc(page, func(p edited) bool { return p.Name == name })
		}
		for ; len(ops) >= 3; ops = ops[3:] {
			name, arg := names[int(ops[1])%len(names)], int(ops[2])
			i := at(name)
			switch ops[0] % 3 {
			case 0:
				if i >= 0 {
					page = slices.Delete(page, i, i+1)
				}
			case 1:
				if to := names[arg%len(names)]; i >= 0 && at(to) < 0 {
					page[i].Name = to
				}
			case 2:
				if i < 0 {
					page = append(page, edited{agentspec.Profile{Name: name, Model: models[arg%len(models)]}, ""})
				}
			}
		}
		var ours []agentspec.Profile
		var renames []Rename
		want := map[string]string{}
		for _, p := range page {
			ours = append(ours, p.Profile)
			want[p.Name] = p.Model
			if p.from != "" && p.from != p.Name {
				renames = append(renames, Rename{From: p.from, To: p.Name})
			}
		}

		res, err := MergeAgents(claudeWith(base...), claudeWith(ours...), claudeWith(base...),
			AgentsMergeOptions{ProfileRenames: map[string][]Rename{"claude": renames}}, nil)
		if err != nil {
			t.Fatalf("renames %v: %v", renames, err)
		}
		got := map[string]string{}
		for _, p := range res.Agents["claude"].Profiles {
			if _, twice := got[p.Name]; twice {
				t.Fatalf("%s is there twice", p.Name)
			}
			got[p.Name] = p.Model
		}
		if len(got) != len(want) {
			t.Fatalf("renames %v: profiles %v, want %v", renames, got, want)
		}
		for name, model := range want {
			if got[name] != model {
				t.Fatalf("renames %v: profiles %v, want %v", renames, got, want)
			}
		}
	})
}
