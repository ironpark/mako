package gui

import (
	"os"
	"path/filepath"
	"runtime"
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
	id, l := m.newLaunch(newSession{NodeID: "local", Project: "/work", Agent: "claude"})
	m.dropOnLaunch(id, l, dropped)
	// On Unix (including macOS), remove originals immediately after drop: the
	// open file descriptors must survive until the background copies complete.
	if runtime.GOOS != "windows" {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	probeUntil(t, p, "copies attached", func() bool {
		return len(chat) == 3 && len(signal.Peek(l.Form).Attached) == 3 && l.pasting == 0
	})
	if runtime.GOOS == "windows" {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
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

// On macOS, $TMPDIR is under /var/folders while resolved paths start with
// /private/var/folders. Symlink-aliased temp roots must still match, and
// symlinks or folders inside TemporaryItems must not leak or fail as copies.
func TestFloatingScreenshotSymlinkAliasAndGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink temp alias test is unix-specific")
	}
	m, _ := launchTestModel(t)
	realTmp := t.TempDir()
	aliasTmp := filepath.Join(t.TempDir(), "tmp-link")
	if err := os.Symlink(realTmp, aliasTmp); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, aliasTmp)
	}
	p := probed(t, m)
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/work"}})

	realCapDir := filepath.Join(realTmp, "TemporaryItems", "NSIRD_screencaptureui_alias")
	if err := os.MkdirAll(realCapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realShot := filepath.Join(realCapDir, "shot.png")
	if err := os.WriteFile(realShot, []byte("pixels"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(realCapDir, "escape.png")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realCapDir, "folder")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	var got []string
	m.handOver("s", []string{realShot, escapeLink, subDir}, func(paths []string) { got = paths })
	probeUntil(t, p, "alias copy attached", func() bool { return len(got) == 2 })
	if filepath.Dir(got[0]) != clipboardDir() {
		t.Fatalf("resolved real-path screenshot was not copied: %q", got[0])
	}
	if got[1] != subDir {
		t.Fatalf("directory inside TemporaryItems = %q, want %q", got[1], subDir)
	}
	if data, err := os.ReadFile(got[0]); err != nil || string(data) != "pixels" {
		t.Fatalf("copied data = %q, %v", data, err)
	}
	if ext := cleanCopyExt("weird.*png"); ext != ".png" {
		t.Fatalf("cleanCopyExt = %q, want .png", ext)
	}
}
