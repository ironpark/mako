package sshremote

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseMakodVersion(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"makod v0.6.1-72-g349b7d44\n": "v0.6.1-72-g349b7d44",
		"v0.6.1\n":                    "v0.6.1",
		"":                            "",
		"makod\n":                     "",
	} {
		if got := ParseMakodVersion(in); got != want {
			t.Errorf("ParseMakodVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStaleDaemon(t *testing.T) {
	t.Parallel()
	cur := &protocol.Node{Version: "v0.6.1-72-g349b7d44", Revision: protocol.Revision}
	if why := StaleDaemon(cur, "v0.6.1-72-g349b7d44"); why != "" {
		t.Errorf("same version: %q, want none", why)
	}
	if why := StaleDaemon(cur, ""); why != "" {
		t.Errorf("unknown installed version: %q, want none", why)
	}
	old := &protocol.Node{Version: "v0.6.1-50-g9073bd7e", Revision: protocol.Revision}
	if why := StaleDaemon(old, "v0.6.1-72-g349b7d44"); !strings.Contains(why, "v0.6.1-50-g9073bd7e") || !strings.Contains(why, "v0.6.1-72-g349b7d44") {
		t.Errorf("replaced binary: %q, want both versions named", why)
	}
	older := &protocol.Node{Version: "v0.6.1-72-g349b7d44", Revision: protocol.Revision - 1}
	if why := StaleDaemon(older, "v0.6.1-72-g349b7d44"); !strings.Contains(why, "revision") {
		t.Errorf("older revision: %q, want the revision named", why)
	}
}
