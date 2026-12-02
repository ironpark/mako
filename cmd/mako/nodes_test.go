package main

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/sshremote"
)

func TestOutdatedNote(t *testing.T) {
	n := &protocol.Node{Name: "studio", Version: "v0.6.1-50-g9073bd7e", Features: []string{
		sshremote.FeatureSSH, sshremote.FeatureSSHDaemon, sshremote.FeatureSSHDaemonOutdated + "=v0.6.1-72-g349b7d44",
	}}
	note := outdatedNote(n)
	for _, want := range []string{"studio", "v0.6.1-50-g9073bd7e", "v0.6.1-72-g349b7d44", "restart"} {
		if !strings.Contains(note, want) {
			t.Errorf("outdatedNote = %q, want it to name %q", note, want)
		}
	}
	if note := outdatedNote(&protocol.Node{Name: "fresh", Features: []string{sshremote.FeatureSSHDaemon}}); note != "" {
		t.Errorf("outdatedNote of an up-to-date host = %q, want none", note)
	}
}

func TestMatchNodeTakesShortIDs(t *testing.T) {
	nodes := []*protocol.Node{
		{Id: "19cc8d0c81ca8fe1a8fa0037a8673449", Name: "laptop"},
		{Id: "68465ef99dbbde2ddea05d54a3f681b6", Name: "studio"},
		{Id: "68aaaaaa000000000000000000000000", Name: "other"},
		{Id: "ssh:5d9cbc8045bedf78", Name: "tailscale-mac-studio"},
	}
	for ref, want := range map[string]string{
		"68465ef9":                         "68465ef99dbbde2ddea05d54a3f681b6",
		"68465ef99dbbde2ddea05d54a3f681b6": "68465ef99dbbde2ddea05d54a3f681b6",
		"studio":                           "68465ef99dbbde2ddea05d54a3f681b6",
		"ssh:5d9c":                         "ssh:5d9cbc8045bedf78",
		"tailscale-mac-studio":             "ssh:5d9cbc8045bedf78",
	} {
		if got, n := matchNode(nodes, ref); n != 1 || got != want {
			t.Errorf("matchNode(%q) = (%q, %d), want (%q, 1)", ref, got, n, want)
		}
	}
	if _, n := matchNode(nodes, "68"); n != 2 {
		t.Errorf("matchNode of a prefix two IDs share = %d matches, want 2", n)
	}
	if _, n := matchNode(nodes, "nope"); n != 0 {
		t.Errorf("matchNode of an unknown node = %d matches, want 0", n)
	}
}
