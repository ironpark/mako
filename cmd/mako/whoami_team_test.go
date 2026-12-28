package main

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// The daemon knows who leads a session by now, its environment who did first.
func TestWhoamiTellsTheLeadOfNow(t *testing.T) {
	for name, c := range map[string]struct {
		was        whoamiSession
		lead, mode string
	}{
		"left":     {whoamiSession{Mode: "subagent", ParentSessionID: "old", ParentNodeID: "n"}, "", "main"},
		"joined":   {whoamiSession{Mode: "main"}, "new", "subagent"},
		"switched": {whoamiSession{Mode: "subagent", ParentSessionID: "old"}, "new", "subagent"},
		"another":  {whoamiSession{Mode: "review"}, "new", "review"},
	} {
		got := c.was
		enrichWhoamiSession(&got, &protocol.SessionInfo{ParentSessionId: c.lead})
		if got.ParentSessionID != c.lead || got.ParentNodeID != "" || got.Mode != c.mode {
			t.Errorf("%s: led by %q of %q, mode %q", name, got.ParentSessionID, got.ParentNodeID, got.Mode)
		}
	}
}
