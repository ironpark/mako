package gui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A file dragged from a floating screenshot's thumbnail is where an agent
// may not read, so a chat and a new session are given a copy of it, and
// nothing of one that is already gone.
func TestAScreenshotDraggedFromItsThumbnailIsCopied(t *testing.T) {
	m, _ := launchTestModel(t)
	isolateTemp(t) // after the daemon's socket, whose path must be short
	p := probed(t, m)
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/work"}})

	dir := filepath.Join(screenshotDir(), "NSIRD_screencaptureui_x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "notes.txt")
	shot, recording := filepath.Join(dir, "Screenshot 1.png"), filepath.Join(dir, "Recording 1.mov")
	for _, path := range []string{other, shot, recording} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dropped := []string{other, shot, filepath.Join(dir, "gone.png"), recording}

	var chat []string
	m.handOver("s", dropped, func(paths []string) { chat = paths })
	p.Frame()
	_, l := m.newLaunch(newSession{NodeID: "local", Project: "/work", Agent: "claude"})
	m.dropOnLaunch(l, dropped)
	if err := os.RemoveAll(dir); err != nil { // as macOS does
		t.Fatal(err)
	}

	for where, got := range map[string][]string{"chat": chat, "new session": signal.Peek(l.Form).Attached} {
		if len(got) != 3 || got[0] != other {
			t.Fatalf("%s: attached %q", where, got)
		}
		for i, was := range []string{shot, recording} {
			held := got[i+1]
			if filepath.Dir(held) != clipboardDir() || filepath.Ext(held) != filepath.Ext(was) {
				t.Errorf("%s: %s was attached as %s", where, was, held)
			}
			if data, err := os.ReadFile(held); err != nil || string(data) != filepath.Base(was) {
				t.Errorf("%s: the copy of %s holds %q, %v", where, was, data, err)
			}
		}
	}
}
