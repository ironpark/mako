package gui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A path followed from a session opens on its node: an image in the
// preview, another file in a tab at its line, one relative to where the
// program is; one that is not there says so.
func TestFollowedPathsOpenOnTheSessionsNode(t *testing.T) {
	m, p, _, _ := docProbe(t, "notes.txt", "x", false)
	self := signal.Peek(m.sessions.Conn).Self.GetId()
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: self, Agent: "claude", Project: "/elsewhere"}})

	signal.Set(m.chrome.DetailsOpen, false)
	m.followLink("s", "file://"+shot, "")
	probeUntil(t, p, "the preview", func() bool { return signal.Peek(m.files.Preview).Path == shot })
	if !signal.Peek(m.chrome.DetailsOpen) || signal.Peek(m.chrome.DetailTab) != filesTab {
		t.Fatal("the preview opened out of sight")
	}

	m.followLink("s", "main.go:3", dir)
	id := docTabID(self, filepath.Join(dir, "main.go"))
	probeUntil(t, p, "the file's tab", func() bool { d, ok := m.doc(id); return ok && !d.Loading })

	m.followLink("s", "missing.go", dir)
	probeUntil(t, p, "the error", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleText, Tf("Could not open %s", "missing.go"))
		return ok
	})
}
