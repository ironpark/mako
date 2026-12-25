package spec

import (
	"strings"
	"testing"
)

func TestAvatarNormalized(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in, want Avatar
	}{
		{"zero", Avatar{}, Avatar{}},
		{"trimmed", Avatar{Bot: " Cat ", Color: "#1F7CF2"}, Avatar{Bot: "cat", Color: "#1f7cf2"}},
		{"unknown bot kept", Avatar{Bot: "narwhal"}, Avatar{Bot: "narwhal"}},
		{"bad colour dropped", Avatar{Bot: "cat", Color: "blue"}, Avatar{Bot: "cat"}},
		{"colour of six other letters", Avatar{Color: "#zzzzzz"}, Avatar{}},
		{"picture over bot", Avatar{Bot: "cat", Picture: "aGk="}, Avatar{Picture: "aGk="}},
		{"broken picture shows the bot", Avatar{Bot: "cat", Picture: "no!"}, Avatar{Bot: "cat"}},
		{"huge picture", Avatar{Picture: strings.Repeat("a", MaxAvatarPicture+4)}, Avatar{}},
	} {
		if got := tc.in.Normalized(); got != tc.want {
			t.Errorf("%s: Normalized = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestProfileInheritsAvatar(t *testing.T) {
	a := Agent{Avatar: Avatar{Bot: "brain", Color: "#d97757"}}
	if got := (Profile{}).EffectiveAvatar(a); got != a.Avatar {
		t.Errorf("a profile with none shows %+v, want its agent's", got)
	}
	// An avatar is one choice: a bot of its own does not take the agent's colour.
	if got := (Profile{Avatar: Avatar{Bot: "cat"}}).EffectiveAvatar(a); got != (Avatar{Bot: "cat"}) {
		t.Errorf("a profile's own bot shows %+v", got)
	}
	if got := (Profile{Avatar: Avatar{Picture: "no!"}}).EffectiveAvatar(a); got != a.Avatar {
		t.Errorf("a profile with a broken picture shows %+v, want its agent's", got)
	}
}
