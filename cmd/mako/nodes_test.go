package main

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOutdatedNote(t *testing.T) {
	t.Parallel()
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

	// Revision-outdated daemon whose installed binary matches the running one
	// must ask to upgrade rather than claiming "runs v1, not v1".
	revOld := &protocol.Node{
		Name:     "studio",
		Version:  "v0.6.1",
		Revision: protocol.Revision - 1,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon, sshremote.FeatureSSHDaemonOutdated},
	}
	revNote := outdatedNote(revOld)
	if !strings.Contains(revNote, "upgrade") || strings.Contains(revNote, "not v0.6.1") {
		t.Errorf("outdatedNote for older revision = %q, want upgrade guidance without self-contradiction", revNote)
	}
}

func TestLegacyDaemonNote(t *testing.T) {
	t.Parallel()
	n := &protocol.Node{
		Name:   "studio",
		Source: "ssh",
		Features: []string{
			sshremote.FeatureSSH, sshremote.FeatureSSHDaemon, sshremote.FeatureSSHLegacyDaemon + "=/Users/lee/.mako-ssh",
		},
	}
	note := legacyDaemonNote(n)
	for _, want := range []string{"studio", "/Users/lee/.mako-ssh", `kill "$(cat '/Users/lee/.mako-ssh/makod.lock')"`} {
		if !strings.Contains(note, want) {
			t.Errorf("legacyDaemonNote = %q, want it to name %q", note, want)
		}
	}
	if strings.Contains(note, "mako daemon stop") {
		t.Errorf("legacyDaemonNote = %q, must not mention mako daemon stop", note)
	}
	if note := legacyDaemonNote(&protocol.Node{Name: "fresh", Source: "ssh", Features: []string{sshremote.FeatureSSHDaemon}}); note != "" {
		t.Errorf("legacyDaemonNote of a host without one = %q, want none", note)
	}
	meshPeer := &protocol.Node{
		Name:   "studio",
		Source: "mesh",
		Features: []string{
			sshremote.FeatureSSH, sshremote.FeatureSSHDaemon, sshremote.FeatureSSHLegacyDaemon + "=/Users/lee/.mako-ssh",
		},
	}
	if note := legacyDaemonNote(meshPeer); note != "" {
		t.Errorf("legacyDaemonNote of a mesh node = %q, want none", note)
	}
}

func TestMatchNodeTakesShortIDs(t *testing.T) {
	t.Parallel()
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

	// Duplicate node names (e.g. mesh peer + SSH host both named "studio") are ambiguous,
	// while an exact node ID always wins even if an earlier node shares that string as its name.
	ambig := []*protocol.Node{
		{Id: "11111111111111111111111111111111", Name: "studio"},
		{Id: "ssh:2222222222222222", Name: "studio"},
		{Id: "33333333333333333333333333333333", Name: "ssh:4444444444444444"},
		{Id: "ssh:4444444444444444", Name: "box"},
	}
	if got, n := matchNode(ambig, "studio"); n != 2 || got != "" {
		t.Errorf("matchNode(duplicate name) = (%q, %d), want (\"\", 2)", got, n)
	}
	if got, n := matchNode(ambig, "ssh:4444444444444444"); n != 1 || got != "ssh:4444444444444444" {
		t.Errorf("matchNode(exact ID matching earlier name) = (%q, %d), want (\"ssh:4444444444444444\", 1)", got, n)
	}
}
