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
